package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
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
// Service registration binds only then; recreation instead follows the
// broker engine identity on every forward gate.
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
// made once per engine process like every other owner's. Outside release work,
// and for a yard whose runtime this process recreated, the instance decides, so
// the recreated runtime is verified once its install finishes.
func (cli *CLI) serviceYardUninitialized(target configTarget, instance ports.InstanceInfo) bool {
	if source := cli.activation; source == nil || source.recreatedYard(target.Name) {
		return instanceUninitialized(target, instance)
	}
	return cli.noteYardUninitialized(target, instance)
}

// serviceRuntimeMissing names the commands that reinstall a service runtime
// whose settings remain; a registration left by an interrupted teardown is
// removed first. Without a registration the pool is no longer recorded, so
// the default pool is named.
func (cli *CLI) serviceRuntimeMissing(definition profile.Definition, yard string) (string, error) {
	service := definition.InfrastructureService
	records, err := cli.serviceYardRecords(service.ID, yard)
	if err != nil {
		return "", err
	}
	if len(records) != 0 {
		pool := records[0].Pool
		return fmt.Sprintf("service %s has no runtime in yard %s but keeps its registration; run %s, then %s", service.ID, yard, serviceRemoveCommand(service.ID, pool), serviceInstallCommand(service.ID, yard, pool)), nil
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

// serviceRecreation replaces the in-place update of a registered service
// runtime with ordinary teardown and service install. Without a registration
// the native owner updates the runtime in place and registers it afterwards.
type serviceRecreation struct {
	cli        *CLI
	configHome string
	definition profile.Definition
	runYard    func(context.Context, string, io.Writer, ...string) error
	// target and operation scope a declined recreation to this update.
	target    releasetransition.ReleaseID
	operation string
	consent   liveWorkConsent
	// liveWork reads the runtime's live work; nil uses the profile handler.
	liveWork func(context.Context, *serviceSelection) []audit.ServiceLiveWork
	// kept is set once this process declined to interrupt live work.
	kept bool
}

// errLiveWorkKept ends a recreation the operator declined before any effect.
var errLiveWorkKept = errors.New("the operator kept its live work")

// serviceRecreationPlan is empty for an unregistered runtime. A refusal keeps
// the runtime and its previous engine.
type serviceRecreationPlan struct {
	selection *serviceSelection
	loaded    config.Loaded
	refusal   error
}

// serviceRuntimeStopper stops a runtime whose session loss the approved plan
// disclosed. The guard still fences new SSH connections first.
// serviceEngineObserver reports whether a stage's installed engine differs
// from the target release's. Only an engine change recreates a runtime; any
// other drift is repaired in place.
type serviceEngineObserver interface {
	StageEngineChanged(context.Context, ports.ReconcileStageID) (bool, error)
}

// The native runtime reports its engine; without it no runtime is recreated.
var _ serviceEngineObserver = reconcileruntime.Runtime{}

func stageEngineChanged(ctx context.Context, platform ports.ReconcileStageRunner, stage ports.ReconcileStageID) (bool, error) {
	observer, ok := platform.(serviceEngineObserver)
	if !ok {
		return false, nil
	}
	return observer.StageEngineChanged(ctx, stage)
}

type serviceRuntimeStopper interface {
	RunApprovedMigrationStop(context.Context) error
}

type serviceRecreationPreflight interface {
	PrepareServiceRecreation(context.Context) error
	CheckServiceRecreation(context.Context) error
}

// PreflightActivation runs before the release journal is opened. Ownership
// refusals keep their existing preserve-and-warn behavior; start prerequisites
// must instead stop the entire transition before teardown can remove anything.
func (reconciler *activationStageReconciler) PreflightActivation(ctx context.Context) error {
	if reconciler.recreation == nil {
		return nil
	}
	applicability, err := reconciler.inspectApplicability(ctx)
	if err != nil || !applicability.applies {
		return err
	}
	platform, err := reconciler.platform(ctx, applicability)
	if err != nil {
		return err
	}
	changed, err := stageEngineChanged(ctx, platform, reconciler.stage)
	if err != nil || !changed {
		return err
	}
	plan, err := reconciler.recreation.assess(ctx, applicability.target)
	if err != nil || plan.selection == nil || plan.refusal != nil {
		return err
	}
	preflight, ok := platform.(serviceRecreationPreflight)
	if !ok {
		return errors.New("service recreation start preflight is unavailable")
	}
	if reconciler.authorize != nil {
		if err := reconciler.authorize(ctx); err != nil {
			return err
		}
		platform, err = reconciler.platform(ctx, applicability)
		if err != nil {
			return err
		}
		preflight, ok = platform.(serviceRecreationPreflight)
		if !ok {
			return errors.New("service recreation start preflight is unavailable")
		}
	}
	// A missing record is prepared before refusing, so one reboot suffices.
	// A preparation failure must not hide the independent route/guard checks.
	err = domain.CollectRefusals(preflight.PrepareServiceRecreation(ctx), preflight.CheckServiceRecreation(ctx))
	if err != nil {
		fmt.Fprintf(reconciler.recreation.cli.options.Stderr, "service recreation preflight: %v\n", err)
		return serviceRecreationPrerequisiteError{yard: applicability.target, err: err}
	}
	return nil
}

type serviceRecreationPrerequisiteError struct {
	yard string
	err  error
}

func (failure serviceRecreationPrerequisiteError) Error() string { return failure.err.Error() }
func (failure serviceRecreationPrerequisiteError) Unwrap() error { return failure.err }
func (failure serviceRecreationPrerequisiteError) ActivationDiagnostic() (string, string) {
	causes := []error{failure.err}
	if refusals, ok := failure.err.(*domain.Refusals); ok {
		causes = refusals.Unwrap()
	}
	messages := make([]string, len(causes))
	for index, cause := range causes {
		messages[index] = cause.Error()
	}
	return boundedStepList("service recreation in yard "+failure.yard+" cannot start its replacement (full details: stderr): ", messages, "; ", "host safety refusals"),
		"resolve the reported host safety prerequisites, reboot the host once if the guard is unread, then run yard update"
}

// assess proves the exact registered owner before any effect. Each ownership
// finding is collected independently and leaves the runtime as it is; a
// failed read is an error that blocks the stage for a retry.
func (recreation *serviceRecreation) assess(ctx context.Context, yard string) (serviceRecreationPlan, error) {
	cli, service := recreation.cli, recreation.definition.InfrastructureService
	home, _, owner, err := cli.servicePaths()
	if err != nil {
		return serviceRecreationPlan{}, err
	}
	registry := ownerservice.Registry{Root: filepath.Join(home, "services")}
	records, err := cli.serviceYardRecords(service.ID, yard)
	if err != nil {
		return serviceRecreationPlan{}, err
	}
	if len(records) == 0 {
		return serviceRecreationPlan{}, nil
	}
	loaded, err := cli.resolveReleaseTransitionContext(ctx, yard, recreation.configHome)
	if err != nil {
		return serviceRecreationPlan{}, err
	}
	record := records[0]
	selection := &serviceSelection{definition: recreation.definition, record: record, registry: registry, publication: filepath.Join(home, service.RouteRoot, "services")}
	var findings []error
	if len(records) > 1 {
		findings = append(findings, fmt.Errorf("yard %s has %d registrations", yard, len(records)))
	}
	if record.Owner != owner {
		findings = append(findings, fmt.Errorf("its registration belongs to installation %s", record.Owner))
	}
	if recreation.declined(home, record) {
		findings = append(findings, errors.New("the operator kept its live work during this update; yard update recreates it once that work has ended"))
	}
	if loaded.Context.AccessKind != domain.AccessLocal {
		findings = append(findings, errors.New("its yard is not a local runtime"))
	} else {
		uuid, ownership, err := cli.serviceRuntime(ctx, loaded, recreation.definition)
		var unproven serviceRuntimeUnproven
		switch {
		case errors.As(err, &unproven):
			findings = append(findings, err)
		case err != nil:
			return serviceRecreationPlan{}, err
		case uuid != record.UUID || ownership != record.Ownership || loaded.Context.IncusProject != record.Project || loaded.Context.YardInstanceName != record.Instance:
			findings = append(findings, errors.New("its infrastructure service runtime changed"))
		}
	}
	return serviceRecreationPlan{selection: selection, loaded: loaded, refusal: domain.CollectRefusals(findings...)}, nil
}

func serviceRecreationConsequencePrefix(service string) string {
	return "recreate service " + service + " in yard "
}

func (recreation *serviceRecreation) consequence(plan serviceRecreationPlan) string {
	record := plan.selection.record
	return serviceRecreationConsequencePrefix(record.Service) + record.Yard + " for the new release. Open SSH sessions are interrupted when it stops. " +
		"Teardown removes its instance, Incus project, /srv volume, VMs, leases, base images, SSH config and service registration. " +
		"The replacement gets a new UUID and reuses the shared bridge, storage pool, guard binding, power reconciler and yard settings"
}

// liveWorkItems reads the selected runtime's live work.
func (recreation *serviceRecreation) liveWorkItems(ctx context.Context, plan serviceRecreationPlan) []audit.ServiceLiveWork {
	if recreation.liveWork != nil {
		return recreation.liveWork(ctx, plan.selection)
	}
	return recreation.cli.observeServiceLiveWork(ctx, plan.selection)
}

// liveWorkConsequence tells a plan that live work found at the stop is asked
// about. The work itself is read only then, so it never makes a plan stale.
func (recreation *serviceRecreation) liveWorkConsequence(plan serviceRecreationPlan) string {
	if recreation.liveWork == nil && plan.selection.definition.InfrastructureService.LiveWorkHandler == "" {
		return ""
	}
	record := plan.selection.record
	return fmt.Sprintf("if service %s in yard %s has live work when it is stopped, a separate question, default no, decides whether to interrupt it", record.Service, record.Yard)
}

// admitLiveWork reads the live work immediately before the stop and asks
// about it. Idle work needs no question. It returns the items it read.
func (recreation *serviceRecreation) admitLiveWork(ctx context.Context, plan serviceRecreationPlan) ([]audit.ServiceLiveWork, bool, error) {
	items := recreation.liveWorkItems(ctx, plan)
	if len(items) == 0 {
		return items, true, nil
	}
	record := plan.selection.record
	interrupt, err := recreation.consent.interrupt(ctx, describeLiveWork(record.Service, record.Yard, items))
	return items, interrupt, err
}

// declined reports whether this update already kept the registration's
// runtime for its live work, in this process or an earlier one.
func (recreation *serviceRecreation) declined(home string, record ownerservice.Registration) bool {
	if recreation.kept {
		return true
	}
	if recreation.operation == "" {
		return false
	}
	events, err := (audit.ServiceHistory{Home: home}).Read(audit.ServiceHistoryRetention)
	if err != nil {
		return false
	}
	for _, event := range events {
		if event.Service == record.Service && event.Yard == record.Yard {
			return event.Status == "declined" && event.OperationID == recreation.operation && event.TargetRelease == string(recreation.target)
		}
	}
	return false
}

// record appends the recreation's outcome and the live work it ended or kept
// to the owner's service history.
func (recreation *serviceRecreation) record(record ownerservice.Registration, status, code string, items []audit.ServiceLiveWork) error {
	home, _, _, err := recreation.cli.servicePaths()
	if err != nil {
		return err
	}
	operation := recreation.operation
	if operation == "" {
		operation = recreation.cli.ensureOperationID()
	}
	// The service yard and each item's yard are recorded with their IDs, so
	// a yard renamed later still finds its items.
	configHome, _, _, _ := recreation.cli.yardRenameRoots()
	yardID := func(name string) string {
		if !filepath.IsAbs(configHome) || !domain.SafeName(name) {
			return ""
		}
		id, _, _ := config.ReadYardIdentity(configHome, name)
		return id
	}
	items = slices.Clone(items)
	for index := range items {
		items[index].YardID = yardID(items[index].Yard)
	}
	event := audit.ServiceEvent{
		OperationID: operation, Service: record.Service, Yard: record.Yard, YardID: yardID(record.Yard),
		Action: "recreate", Reason: "release-update", Status: status, ErrorCode: code,
		TargetRelease: string(recreation.target), LiveWork: items,
	}
	history := audit.ServiceHistory{Home: home}
	if clock := recreation.cli.options.Clock; clock != nil {
		history.Now = clock.Now
	}
	return history.Record(event)
}

func (recreation *serviceRecreation) warning(yard string, refusal error) string {
	id := recreation.definition.InfrastructureService.ID
	pool, err := recreation.cli.serviceYardPool(id, yard)
	if err != nil {
		pool = "default"
	}
	return fmt.Sprintf("service %s in yard %s keeps its previous engine: %v; recreate it with %s, then %s", id, yard, refusal, serviceRemoveCommand(id, pool), serviceInstallCommand(id, yard, pool))
}

// run rechecks the exact owner, stops the runtime with its disclosed session
// loss, then removes and reinstalls it through the ordinary commands.
// A declined question returns errLiveWorkKept after recording it, so this
// update's later checks keep the runtime with its warning.
func (recreation *serviceRecreation) run(ctx context.Context, plan serviceRecreationPlan, platform ports.ReconcileStageRunner) error {
	var items []audit.ServiceLiveWork
	code, err := recreation.recreate(ctx, plan, platform, &items)
	status := "success"
	switch {
	case errors.Is(err, errLiveWorkKept):
		status = "declined"
		recreation.kept = true
	case err != nil:
		status = "failure"
	}
	if code == "" && status == "failure" {
		// A failed question changed nothing; the stage fails for a retry.
		return err
	}
	if historyErr := recreation.record(plan.selection.record, status, code, items); historyErr != nil {
		fmt.Fprintf(recreation.cli.options.Stderr, "service history: %v\n", historyErr)
	}
	if status == "declined" {
		fmt.Fprintln(recreation.cli.options.Stderr, recreation.warning(plan.selection.record.Yard, errLiveWorkKept))
	}
	return err
}

// recreate returns the failed step's history code with its error.
func (recreation *serviceRecreation) recreate(ctx context.Context, plan serviceRecreationPlan, platform ports.ReconcileStageRunner, items *[]audit.ServiceLiveWork) (string, error) {
	cli, record := recreation.cli, plan.selection.record
	if err := cli.checkServiceSelection(ctx, plan.loaded, plan.selection); err != nil {
		return "owner_changed", err
	}
	preflight, ok := platform.(serviceRecreationPreflight)
	if !ok {
		return "preflight_failed", errors.New("service recreation start preflight is unavailable")
	}
	if err := preflight.CheckServiceRecreation(ctx); err != nil {
		fmt.Fprintf(cli.options.Stderr, "service recreation preflight: %v\n", err)
		return "preflight_failed", serviceRecreationPrerequisiteError{yard: record.Yard, err: err}
	}
	stopper, ok := platform.(serviceRuntimeStopper)
	if !ok {
		return "stop_failed", errors.New("the approved service runtime stop is unavailable")
	}
	// The live work question reads the work immediately before the stop.
	live, interrupt, err := recreation.admitLiveWork(ctx, plan)
	*items = live
	if err != nil {
		return "", err
	}
	if !interrupt {
		return "", errLiveWorkKept
	}
	// Teardown refuses live SSH sessions; the approved plan already ends them.
	if err := stopper.RunApprovedMigrationStop(ctx); err != nil {
		return "stop_failed", fmt.Errorf("stop service %s runtime in yard %s: %w", record.Service, record.Yard, err)
	}
	run := recreation.runYard
	if run == nil {
		run = cli.runReleaseTransitionYardCommand
	}
	// Ordinary teardown rechecks the captured registration and retires it.
	if err := run(ctx, record.Yard, cli.options.Stderr, "teardown", "--yes"); err != nil {
		return "teardown_failed", fmt.Errorf("remove service %s runtime in yard %s: %w", record.Service, record.Yard, err)
	}
	// A same-release repair caches the removed guest's installed view; the
	// install must read the desired settings it applies.
	if cli.activation != nil {
		cli.activation.leaveRecreatedYardToInstall(record.Yard, cli.activation.request.ConfigHome)
	}
	install := serviceInstallArguments(record.Service, record.Yard, record.Pool)
	if err := run(ctx, record.Yard, cli.options.Stderr, append(install, "--yes")...); err != nil {
		return "install_failed", serviceReinstallError{command: "yard " + strings.Join(install, " "), yard: record.Yard, err: err}
	}
	return "", nil
}

type serviceReinstallError struct {
	command, yard string
	err           error
}

func (failure serviceReinstallError) Error() string {
	return fmt.Sprintf("reinstall service runtime in yard %s: %v", failure.yard, failure.err)
}
func (failure serviceReinstallError) Unwrap() error { return failure.err }
func (failure serviceReinstallError) ActivationDiagnostic() (string, string) {
	return "the service runtime in yard " + failure.yard + " was removed for recreation but its install did not finish", failure.command
}

// bindServiceRecreation lets every forward activation, including readiness
// and same-release gates, recreate a registered service runtime whose engine
// differs from the target release's instead of updating it in place; other
// drift is repaired in place. A refused recreation therefore stays refused.
// Rollback activates an older engine, which updates in place.
func (cli *CLI) bindServiceRecreation(request releasetransition.ProcessRequest, reconcilers []releasetransition.V2ActivationReconciler) []releasetransition.V2ActivationReconciler {
	if request.Direction == releasetransition.DirectionActivatePrevious {
		return reconcilers
	}
	for _, owner := range reconcilers {
		stage, ok := owner.(*activationStageReconciler)
		if !ok {
			continue
		}
		if definition, declared := cli.activationService(stage.ID()); declared {
			stage.recreation = &serviceRecreation{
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
