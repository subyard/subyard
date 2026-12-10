package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

// activeReleaseRepair is the only installed-versus-desired decision. The
// request identifies the operation; the journal and current link prove repair.
func activeReleaseRepair(request releasetransition.ProcessRequest) bool {
	return activeReleaseRepairCheckpoint(request) != ""
}

func activeReleaseRepairCheckpoint(request releasetransition.ProcessRequest) releasetransition.JournalCheckpoint {
	if request.Mode != releasetransition.ProcessInspect && request.Mode != releasetransition.ProcessConverge {
		return ""
	}
	links, err := releasetransition.NewRuntimeLinkStore(request.RuntimeRoot)
	if err != nil {
		return ""
	}
	active, err := links.Observe()
	if err != nil || active.Active == "" || active.Active != request.Target {
		return ""
	}
	store, err := releasetransition.NewPOSIXV2Store(request.ConfigHome)
	if err != nil {
		return ""
	}
	snapshot, err := store.ReadCurrentJournal()
	if err != nil || !snapshot.Exists {
		return ""
	}
	journal, err := releasetransition.ParseJournal(snapshot.Payload)
	if err == nil && journal.Goal.Target == active.Active &&
		(journal.Checkpoint == releasetransition.JournalComplete ||
			journal.Releases.From == journal.Goal.Target && journal.ArtifactDigest == request.ArtifactDigest && journal.RegistryDigest == request.RegistryDigest) {
		return journal.Checkpoint
	}
	return ""
}

type releaseConfiguration struct {
	request  releasetransition.ProcessRequest
	repair   bool
	complete bool
	mutex    sync.Mutex
	yards    map[string]releaseYardConfiguration
	// pending is the activation's one deferral record for pending configuration.
	pending pendingYardDeferral
	// uninitialized names the yards this process leaves to their own init.
	uninitialized map[string]bool
	// recreated names the yards whose service runtime this process recreated.
	recreated map[string]bool
}

type releaseYardConfiguration struct {
	loaded config.Loaded
	err    error
	// unobserved marks a yard left to its init: its context is the desired
	// one, never read from the guest, and is not installed state.
	unobserved bool
}

// Scope and configuration view are separate contracts. Completed readiness is
// release-wide even without a repair request; source work retains its approved
// selected scope until its checkpoint is published.
func (source *releaseConfiguration) materializedScope(cli *CLI, releases releasetransition.ReleasePair,
	home string, goal releasetransition.Goal, artifact, registry releasetransition.Fingerprint, sourceIngress bool,
) (bool, error) {
	if source != nil && source.repair {
		return true, nil
	}
	store, err := releasetransition.NewPOSIXV2Store(home)
	if err != nil {
		return false, err
	}
	snapshot, err := store.ReadCurrentJournal()
	if err != nil {
		return false, err
	}
	var journal releasetransition.JournalRecord
	if snapshot.Exists {
		journal, err = releasetransition.ParseJournal(snapshot.Payload)
		if err != nil {
			return false, err
		}
	}
	matches := snapshot.Exists && journal.Goal == goal && journal.ArtifactDigest == artifact &&
		(registry == "" || journal.RegistryDigest == registry)
	if matches && journal.Checkpoint == releasetransition.JournalComplete &&
		(journal.Releases.From != journal.Releases.Target || journal.SourceIngress != nil) {
		pending, err := releaseCheckpointPublicationPending(cli.options.RepositoryRoot, store)
		if err != nil || pending {
			return false, err
		}
	}
	if sourceIngress && !matches || matches && journal.SourceIngress != nil && journal.Checkpoint != releasetransition.JournalComplete {
		return false, nil
	}
	if releases.From != releases.Target {
		if matches && journal.Checkpoint != releasetransition.JournalComplete && len(journal.Steps) != 0 {
			return false, nil
		}
		return releaseSourceMigrationsComplete(cli.options.RepositoryRoot, store)
	}
	return !snapshot.Exists || matches && (journal.Checkpoint == releasetransition.JournalComplete ||
		journal.Releases.From == journal.Releases.Target), nil
}

func (source *releaseConfiguration) load(ctx context.Context, cli *CLI, yard, home string, files ...*config.ProspectiveFiles) (config.Loaded, error) {
	if !source.repair {
		return cli.loadReleaseTransitionContext(yard, home, nil, files...)
	}
	source.mutex.Lock()
	defer source.mutex.Unlock()
	key := home + "/" + yard
	entry, exists := source.yards[key]
	if !exists {
		// A yard left to its init is decided from a context loaded without any
		// guest read, before every part of resolution that can read the guest,
		// so an unanswering guest of that yard never blocks the other yards.
		loaded, identity, sources, identityErr := cli.discoverReleaseContext(yard, home)
		if identityErr == nil || sources != nil {
			if identityErr == nil {
				identity = loaded
			}
			if identity.Context.AccessKind != domain.AccessRemote &&
				source.uninitializedLocked(ctx, cli, configTarget{Name: yard, Loaded: identity}) {
				identity.Environment = maps.Clone(identity.Environment)
				for name := range sources {
					delete(identity.Environment, name) // discovery placeholders are no inputs
				}
				entry = releaseYardConfiguration{loaded: identity, unobserved: true}
				source.yards[key] = entry
				exists = true
			}
		}
	}
	if !exists {
		entry.loaded, entry.err = cli.resolveInstalledReleaseContext(ctx, yard, home)
		if entry.err == nil && entry.loaded.Context.AccessKind != domain.AccessRemote {
			var target configTarget
			readiness := source.request.Mode == releasetransition.ProcessInspect
			target, _, entry.err = cli.observeInstalledReleaseTarget(ctx, configTarget{Name: yard, Loaded: entry.loaded}, readiness)
			entry.loaded = target.Loaded
		}
		source.yards[key] = entry
	}
	loaded := entry.loaded
	loaded.Environment = maps.Clone(loaded.Environment)
	return loaded, entry.err
}

// installedReleaseTarget is shared by activation and pending-init detection.
// Recorded integration absence stays absent. Unrecorded legacy/core inputs keep
// ordinary desired values; protected core receipts override those when known.
func (cli *CLI) installedReleaseTarget(ctx context.Context, target configTarget) (configTarget, bool, error) {
	return cli.observeInstalledReleaseTarget(ctx, target, false)
}

// observeInstalledReleaseTarget with unavailableUnknown serves readiness
// inspection only. A read that failed because the running guest agent did not
// answer leaves those installed settings unknown, as for an absent or stopped
// instance: owners that need the guest still report the unavailable agent from
// their own observation, and host-side owners, including the gate of an
// ownership-closing shutdown, are judged independently. Convergence keeps the
// refusal; it would otherwise apply desired values over unread installed ones.
// A guest exit status, invalid evidence or a stale read remains a refusal.
func (cli *CLI) observeInstalledReleaseTarget(ctx context.Context, target configTarget, unavailableUnknown bool) (configTarget, bool, error) {
	if err := cli.checkNativeOwner(ctx, target.Loaded); err != nil {
		var refusal *domain.NativeTargetRefusal
		if errors.As(err, &refusal) {
			return target, false, err
		}
	}
	observing := cli
	var probe *guestExecProbe
	if unavailableUnknown {
		_, executor := cli.statusPorts()
		probe = &guestExecProbe{executor: executor}
		operation := *cli
		operation.options.Executor = probe
		observing = &operation
	}
	unavailable := func(err error) bool {
		lost := err != nil && probe != nil && probe.lost
		if probe != nil {
			probe.lost = false
		}
		return lost
	}
	installed, baseline, appliedErr := observing.appliedIntegrationTargetBaseline(ctx, target)
	if unavailable(appliedErr) {
		installed, baseline, appliedErr = target, false, nil
	}
	var guest map[string]string
	var guestErr error
	observed := installed
	if appliedErr != nil {
		observed = target
	}
	if observer, ok := profileActivationPlatform(observing, observed).(interface {
		InstalledReleaseSettings(context.Context) (map[string]string, error)
	}); ok {
		guest, guestErr = observer.InstalledReleaseSettings(ctx)
	}
	if unavailable(guestErr) {
		guest, guestErr = nil, nil
	}
	if appliedErr != nil {
		read := installedReadError{read: "installed-integrations"}
		errors.As(appliedErr, &read)
		appliedErr = installedReadError{read: read.read, cause: fmt.Errorf("yard %s: inspect installed configuration: %w", target.Name, appliedErr)}
	}
	if guestErr != nil {
		guestErr = installedReadError{read: "installed-guest", cause: fmt.Errorf("yard %s: inspect installed guest configuration: %w", target.Name, guestErr)}
	}
	if err := domain.CollectRefusals(appliedErr, guestErr); err != nil {
		return target, baseline, err
	}
	installed.Loaded.Environment = maps.Clone(installed.Loaded.Environment)
	for _, name := range []string{"DEV_USER", "DEV_UID", "ENVIRONMENT_PROFILES", "ALLOWS_CODING_TOOLS", "WEB_PREVIEW_HOST_PORT", "CCUSAGE_PROVISION", "CCUSAGE_VERSION", "CCUSAGE_SHA256_AMD64", "CCUSAGE_SHA256_ARM64"} {
		if _, known := installed.Loaded.Environment[name]; !known {
			if value, present := target.Loaded.Environment[name]; present {
				installed.Loaded.Environment[name] = value
			}
		}
	}
	maps.Copy(installed.Loaded.Environment, guest)
	if installed.installed == nil {
		installed.installed = &installedConfigurationEvidence{known: map[string]bool{}}
	}
	for name := range guest {
		installed.installed.known[name] = true
	}
	if value, known := installed.Loaded.Environment["DEV_USER"]; known {
		installed.Loaded.Context.DevUser = value
	}
	if value, known := installed.Loaded.Environment["DEV_UID"]; known {
		installed.Loaded.Context.DevUID, _ = strconv.Atoi(value)
	}
	if value, known := installed.Loaded.Environment["ALLOWS_CODING_TOOLS"]; known {
		installed.Loaded.Integrations.AllowsCodingTools = value != "false"
	}
	if value, known := installed.Loaded.Environment["ENVIRONMENT_PROFILES"]; known {
		selected := strings.Fields(value)
		installed.Loaded.EnvironmentProfiles = config.EnvironmentProfileSelection{Present: true, Requested: selected, Effective: selected}
	}
	// Effective traces belong to this context too. Pending authoring history
	// remains in the separate desired context, never in an activation input.
	installed.Loaded.Settings = maps.Clone(installed.Loaded.Settings)
	if installed.Loaded.Settings == nil {
		installed.Loaded.Settings = map[string]config.SettingTrace{}
	}
	for name, trace := range installed.Loaded.Settings {
		if trace.Application == config.SettingYardInit {
			delete(installed.Loaded.Settings, name)
		}
	}
	for name, value := range installed.Loaded.Environment {
		definition, known := installed.Loaded.Catalog.LookupSetting(name)
		if known && definition.Application == config.SettingYardInit {
			installed.Loaded.Settings[name] = config.SettingTrace{Name: name, EffectiveValue: value, Kind: definition.Kind, Type: definition.Type, Application: definition.Application, Owner: definition.Owner,
				Aliases: definition.Aliases, Scopes: definition.Scopes, Syncable: definition.Syncable, Merge: definition.Merge, Sensitive: definition.Sensitive,
				Resolutions: []config.SettingResolution{{Scope: config.InstalledSettingScope, Role: config.InstalledSettingRole, Value: value, Status: "effective"}}}
		}
	}
	return installed, baseline, nil
}

// installedReadError names, by fixed text, which installed-state read of a
// yard's configuration view failed; the cause itself is never rendered.
type installedReadError struct {
	read  string
	cause error
}

func (err installedReadError) Error() string { return err.cause.Error() }
func (err installedReadError) Unwrap() error { return err.cause }

// guestExecProbe records whether the guest agent failed to run a command during
// one installed-state read. A guest exit status is an answer, not unavailability.
type guestExecProbe struct {
	executor ports.InstanceExecutor
	lost     bool
}

func (probe *guestExecProbe) Exec(ctx context.Context, project, instance string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	result, err := probe.executor.Exec(ctx, project, instance, request)
	var exit *ports.GuestExitError
	if err != nil && ctx.Err() == nil && !errors.As(err, &exit) {
		probe.lost = true
	}
	return result, err
}

func (source *releaseConfiguration) runtime(runtime reconcileruntime.Runtime) reconcileruntime.Runtime {
	if source != nil && source.repair {
		return runtime.WithInstalledConfiguration()
	}
	return runtime
}

// Every registered activation owner exposes the same constructor-supplied
// context source, including owners that do not currently need yard settings.
func (r *profileRuntimeActivationReconciler) activationConfiguration() *CLI     { return r.cli }
func (r *materializedConfigActivationReconciler) activationConfiguration() *CLI { return r.cli }
func (r *installationActivationReconciler) activationConfiguration() *CLI       { return r.cli }
func (r *activationStageReconciler) activationConfiguration() *CLI              { return r.configuration }

// uninitializedLocked is releaseYardUninitialized for a caller that holds the
// mutex. It reads only the instance, never the guest; a failed read leaves the
// decision to the owners' own observation.
func (source *releaseConfiguration) uninitializedLocked(ctx context.Context, cli *CLI, target configTarget) bool {
	if source.uninitialized[target.Name] {
		return true
	}
	incus, _ := cli.statusPorts()
	if ports.LocalInstallationAbsent(incus) {
		return false
	}
	instance, err := incus.Instance(ctx, target.Loaded.Context.IncusProject, target.Loaded.Context.YardInstanceName)
	if err != nil || !instanceUninitialized(target, instance) {
		return false
	}
	if source.uninitialized == nil {
		source.uninitialized = map[string]bool{}
	}
	source.uninitialized[target.Name] = true
	return true
}

// leaveRecreatedYardToInstall drops the installed view of a yard whose runtime
// recreation removed. Its install, and every later load in this transition,
// reads the yard's desired context like a yard left to its init.
func (source *releaseConfiguration) leaveRecreatedYardToInstall(yard, home string) {
	source.mutex.Lock()
	defer source.mutex.Unlock()
	delete(source.yards, home+"/"+yard)
	if source.uninitialized == nil {
		source.uninitialized = map[string]bool{}
	}
	source.uninitialized[yard] = true
	if source.recreated == nil {
		source.recreated = map[string]bool{}
	}
	source.recreated[yard] = true
}

// recreatedYard reports a yard whose service runtime this process recreated.
func (source *releaseConfiguration) recreatedYard(yard string) bool {
	source.mutex.Lock()
	defer source.mutex.Unlock()
	return source.recreated[yard]
}

// unobservedReleaseYard reports a yard whose activation context was never read
// from its guest because the yard is left to its init. Consumers that never
// defer a yard must not treat that desired-only context as installed state.
func (cli *CLI) unobservedReleaseYard(yard, home string) bool {
	source := cli.activation
	if source == nil {
		return false
	}
	source.mutex.Lock()
	defer source.mutex.Unlock()
	return source.yards[home+"/"+yard].unobserved
}
