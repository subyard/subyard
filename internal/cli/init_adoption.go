package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/adapters/releaseruntime"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/safefs"
	"github.com/Subyard/Subyard/internal/uninstall"
)

// initYardAdoption is the assessed registration of an existing unmarked yard.
type initYardAdoption struct {
	metadata, projectBefore map[string]string
	instanceUUID            string
	native, source          string
	// initProven says a legacy record proves an earlier initialization.
	initProven         bool
	published          bool
	hostBefore         config.PersistentFileSnapshot
	registrationPath   string
	registrationBefore config.PersistentFileSnapshot
	implicitHostBefore config.PersistentFileSnapshot
}

func (execution *initExecution) adopting() bool { return execution.adoption != nil }

// Releases before the removal of init --continue-legacy recorded consent to
// reconcile an unmarked yard here. The record authorizes nothing by itself: it
// proves that this installation initialized the yard, and is then removed.
func legacyRecordPath(yard domain.Context) string {
	return filepath.Join(yard.Paths.ConfigHome, "ownership", "legacy-continuations", yard.YardName+".json")
}

// checkLegacyRecord reports why record does not prove that owner initialized
// exactly this native instance.
func checkLegacyRecord(record config.PersistentFileSnapshot, yard domain.Context, hostID, instanceUUID string) error {
	var stored struct {
		Schema       int            `json:"schema"`
		Scope        string         `json:"scope"`
		OperatorUID  int            `json:"operatorUid"`
		HostID       string         `json:"hostId"`
		Context      domain.Context `json:"context"`
		InstanceUUID string         `json:"instanceUuid"`
	}
	if record.Identity.Mode&0o077 != 0 || len(record.Content) > 16384 {
		return errors.New("it is not a private bounded file")
	}
	if err := json.Unmarshal(record.Content, &stored); err != nil {
		return errors.New("it is not valid JSON")
	}
	if stored.Schema != 1 || stored.Scope != "normal-reconcile" || stored.OperatorUID != os.Getuid() || stored.HostID != hostID ||
		stored.InstanceUUID == "" || stored.InstanceUUID != instanceUUID ||
		stored.Context.IncusProject != yard.IncusProject || stored.Context.YardInstanceName != yard.YardInstanceName ||
		stored.Context.Paths.ConfigHome != yard.Paths.ConfigHome || stored.Context.Paths.DataHome != yard.Paths.DataHome {
		return errors.New("it belongs to another owner or instance")
	}
	return nil
}

// retireLegacyRecord removes the record of a registered or deleted yard. One it
// cannot read safely stays; nothing consults it any more.
func retireLegacyRecord(yard domain.Context) error {
	path := legacyRecordPath(yard)
	record, err := readInitSelectionSnapshot(yard.Paths.ConfigHome, path)
	if err != nil || !record.Exists {
		return nil
	}
	if err := config.RemovePersistentFileSnapshot(yard.Paths.ConfigHome, path, record); err != nil {
		return fmt.Errorf("remove the unused legacy record %s: %w", path, err)
	}
	return nil
}

func (cli *CLI) adoptionSource(ctx context.Context, loaded config.Loaded) (string, error) {
	options, available, err := cli.mutationGateReleaseOptions()
	if err != nil {
		return "", config.OwnerMetadataError("", "yard adoption installed release", "cannot verify installed release and protected history", "", err)
	}
	if !available {
		return "", errors.New("yard adoption requires a verified installed release and completed protected history")
	}
	installation, err := uninstall.ReadInstallationFile(filepath.Join(options.RuntimeRoot, uninstall.ManifestName), loaded.Context.Paths.DataHome, uint32(os.Getuid()))
	if err != nil {
		if uninstall.InstallationAbsent(err) {
			return "", config.OwnerMetadataError(filepath.Join(options.RuntimeRoot, uninstall.ManifestName), "runtime installation inventory", "source is missing (observed metadata unavailable); run yard migrate to assess runtime installation enrollment", "", err)
		}
		return "", err
	}
	identity, err := cli.installationIdentity(options.RuntimeRoot, loaded.Context.Paths.ConfigHome, true)
	if err != nil {
		return "", err
	}
	if err := installation.CheckRoots(identity.ConfigHome, identity.RuntimeRoot, identity.CacheRoot); err != nil {
		return "", config.OwnerMetadataContext(filepath.Join(options.RuntimeRoot, uninstall.ManifestName), "installation inventory", err)
	}
	if err := installation.CheckRuntimeScope(); err != nil {
		return "", config.OwnerMetadataContext(filepath.Join(options.RuntimeRoot, uninstall.ManifestName), "runtime installation inventory", err)
	}
	inspector := releaseruntime.NewSourceInspector(cli.options.RepositoryRoot, cli.options.Stderr)
	defer inspector.Close()
	configDir, tooling, err := inspector.InspectSourceTooling(ctx, options.RuntimeRoot, cli.options.RepositoryRoot)
	if err != nil {
		return "", config.OwnerMetadataError(options.RuntimeRoot, "yard adoption installed configuration assets", "cannot verify sealed installed configuration assets", "", err)
	}
	if current := filepath.Clean(loaded.Context.Paths.ConfigDir); current != configDir {
		return "", config.OwnerMetadataError(options.RuntimeRoot, "yard adoption installed configuration assets", "configuration asset roots differ", "configDir: stored="+config.QuoteMetadataPath(configDir)+", current="+config.QuoteMetadataPath(current), nil)
	}
	proof, err := cli.inspectConfigSourceAdmission(ctx, inspector)
	if err != nil {
		return "", err
	}
	if proof.Metadata.Journal == nil || proof.Metadata.Journal.Checkpoint != releasetransition.JournalComplete {
		return "", errors.New("finish the installed release transition before yard adoption")
	}
	return appoperation.StateDigest([]string{proof.Binding, tooling}), nil
}

// prepareYardAdoption assesses registration of an existing unmarked project.
// Only --adopt requests it, except that ordinary plain init also registers a
// yard whose legacy record proves its earlier initialization.
func (cli *CLI) prepareYardAdoption(ctx context.Context, execution *initExecution, request initArguments, ordinary bool) error {
	runtime, ok := execution.platform.(reconcileruntime.Runtime)
	if !ok {
		if request.adopt {
			return errors.New("yard adoption requires native local assessment")
		}
		return nil
	}
	if request.mode == initConfigs {
		return nil
	}
	state, err := runtime.Incus.ReconcileState(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName, runtime.SRVPool, runtime.SRVVolume, runtime.Yard.IncusBridge)
	if err != nil {
		if request.adopt {
			return fmt.Errorf("yard adoption needs read-only native access: %w", err)
		}
		return nil
	}
	record, recordErr := readInitSelectionSnapshot(runtime.Yard.Paths.ConfigHome, legacyRecordPath(runtime.Yard))
	mark := state.ProjectConfig["user.subyard.installation"]
	if registered := !state.ProjectFound || mark == "1" || mark == domain.AdoptedInstallation; registered && (!request.adopt || cli.registeredInitMigrated) {
		execution.legacyLeftover = ordinary && record.Exists
		return nil
	}
	local := request.mode == initReconcile && request.profile == "" && execution.bootstrap == nil && runtime.Yard.AccessKind == domain.AccessLocal
	if recordErr == nil && record.Exists {
		recordErr = checkLegacyRecord(record, runtime.Yard, execution.hostID, state.Instance.Config["volatile.uuid"])
	}
	proven := recordErr == nil && record.Exists
	if !request.adopt && (!proven || !ordinary || !local) {
		reason := "existing project " + runtime.Yard.IncusProject + " is not registered to this installation"
		if proven {
			return fmt.Errorf("%s; run yard -Y %s init first to register it", reason, runtime.Yard.YardName)
		}
		if recordErr != nil {
			reason += "; its legacy record " + legacyRecordPath(runtime.Yard) + " does not prove an earlier initialization: " + recordErr.Error()
		}
		return fmt.Errorf("%s; use yard -Y %s init --adopt to assess registration and initialization together", reason, runtime.Yard.YardName)
	}
	if !local {
		return errors.New("yard adoption permits only local plain init; reset, configs and profile expansion are not authorized")
	}
	if execution.hostIDPending {
		return errors.New("yard adoption requires the existing protected owner HostID")
	}
	path, err := configScalarAuthoringPath(execution.loaded, config.ScopeYard)
	if err != nil {
		return err
	}
	_ = safefs.RepairPath(path, 0o077)
	registration, err := config.ReadPersistentFileSnapshot(runtime.Yard.Paths.ConfigHome, path)
	if err != nil {
		return fmt.Errorf("yard adoption cannot inspect the protected local yard registration: %w", err)
	}
	var implicitHost config.PersistentFileSnapshot
	if !registration.Exists && runtime.Yard.YardName == "default" {
		// Published historical default init reads host config without creating a yard
		// registration. Bind that genuine protected source and the yard's absence;
		// an unsafe or unreadable explicit record must never select this fallback.
		_ = safefs.RepairPath(filepath.Join(runtime.Yard.Paths.ConfigHome, "config.env"), 0o077)
		implicitHost, err = config.ReadPersistentFileSnapshot(runtime.Yard.Paths.ConfigHome, filepath.Join(runtime.Yard.Paths.ConfigHome, "config.env"))
		if err != nil {
			return fmt.Errorf("yard adoption cannot inspect the protected implicit-default host configuration: %w", err)
		}
		if !implicitHost.Exists {
			return config.OwnerMetadataError(filepath.Join(runtime.Yard.Paths.ConfigHome, "config.env"), "implicit-default host configuration", "source is missing (observed metadata unavailable); required existing protected mode0600 host configuration", "", nil)
		}
		if mode := implicitHost.Identity.Mode & 0777; mode&0o077 != 0 {
			return config.OwnerMetadataError(filepath.Join(runtime.Yard.Paths.ConfigHome, "config.env"), "implicit-default host configuration", fmt.Sprintf("requires existing private host configuration; observed mode=%04o, required no group or other access", mode), "", nil)
		}
	} else {
		if !registration.Exists {
			return config.OwnerMetadataError(path, "local yard registration", "source is missing (observed metadata unavailable); required existing protected mode0600 local yard registration", "", nil)
		}
		if mode := registration.Identity.Mode & 0777; mode&0o077 != 0 {
			return config.OwnerMetadataError(path, "local yard registration", fmt.Sprintf("requires existing private local yard registration; observed mode=%04o, required no group or other access", mode), "", nil)
		}
	}
	// Reconstruct the protected persisted context without scalar command inputs.
	// Derived context values can legitimately appear in engine child environments;
	// compare their meaning rather than treating matching values as redirects.
	persistedEnv := make(map[string]string, len(cli.baseEnv))
	for name, value := range cli.baseEnv {
		persistedEnv[name] = value
	}
	for name, trace := range execution.loaded.Settings {
		delete(persistedEnv, name)
		for _, alias := range trace.Aliases {
			delete(persistedEnv, alias)
		}
	}
	persisted, err := config.Load(config.LoadOptions{Catalog: &cli.catalog, RepositoryRoot: cli.options.RepositoryRoot, OperatorHome: runtime.Yard.Paths.OperatorHome, YardName: runtime.Yard.YardName, Environment: persistedEnv})
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(persisted.Context, execution.loaded.Context) {
		return errors.New("yard adoption refuses temporary owner identity overrides; persist the intended configuration first")
	}

	for name, trace := range execution.loaded.Settings {
		if persisted.Settings[name].EffectiveValue != trace.EffectiveValue {
			return fmt.Errorf("yard adoption refuses temporary %s override; persist the intended configuration first", name)
		}
	}

	source, err := cli.adoptionSource(ctx, execution.loaded)
	if err != nil {
		return err
	}
	adoption, err := assessYardAdoption(ctx, runtime, source, proven)
	if err != nil {
		return err
	}
	hostBefore, err := config.ReadPersistentFileSnapshot(runtime.Yard.Paths.ConfigHome, configsync.HostIDPath(runtime.Yard.Paths.ConfigHome))
	if err != nil {
		return fmt.Errorf("protected owner HostID inspection during yard adoption: %w", err)
	}
	if !hostBefore.Exists {
		return config.OwnerMetadataError(configsync.HostIDPath(runtime.Yard.Paths.ConfigHome), "protected owner HostID", "source is missing during yard adoption", "observed HostID unavailable", nil)
	}
	if hostBefore.Identity.Mode&0o077 != 0 {
		return config.OwnerMetadataError(configsync.HostIDPath(runtime.Yard.Paths.ConfigHome), "protected owner HostID", fmt.Sprintf("unsafe mode during yard adoption; observed mode=%04o, required no group or other access", hostBefore.Identity.Mode&0777), "", nil)
	}
	if strings.TrimSpace(string(hostBefore.Content)) != execution.hostID {
		return config.OwnerMetadataError(configsync.HostIDPath(runtime.Yard.Paths.ConfigHome), "protected owner HostID", "HostID changed during yard adoption", "", nil)
	}
	adoption.hostBefore = hostBefore
	adoption.registrationPath = path
	adoption.registrationBefore = registration
	adoption.implicitHostBefore = implicitHost
	execution.adoption = adoption
	return nil
}

func assessYardAdoption(ctx context.Context, runtime reconcileruntime.Runtime, source string, initProven bool) (*initYardAdoption, error) {
	runtime.InitProven = initProven
	state, resources, metadata, projectBefore, err := runtime.InspectYardAdoption(ctx)
	if err != nil {
		return nil, err
	}
	projects, err := runtime.YardAdoptionProjects(ctx, state.Instance)
	if err != nil {
		return nil, err
	}
	epoch, err := uninstall.ReadOwnerEpoch(runtime.Yard.Paths.DataHome)
	if err != nil {
		return nil, err
	}
	native := appoperation.StateDigest(struct {
		State     ports.ReconcileState
		Resources []ports.TeardownResource
		Projects  []domain.ProjectRecord
		Epoch     uint64
	}{state, resources, projects, epoch})
	return &initYardAdoption{metadata: metadata, projectBefore: projectBefore, instanceUUID: state.Instance.Config["volatile.uuid"], native: native, source: source, initProven: initProven}, nil
}

func (adoption *initYardAdoption) check(ctx context.Context, cli *CLI, execution *initExecution) error {
	if adoption == nil || adoption.published {
		return nil
	}
	configHome := execution.loaded.Context.Paths.ConfigHome
	inputs := map[string]config.PersistentFileSnapshot{configsync.HostIDPath(configHome): adoption.hostBefore, adoption.registrationPath: adoption.registrationBefore}
	if adoption.implicitHostBefore.Exists {
		inputs[filepath.Join(configHome, "config.env")] = adoption.implicitHostBefore
	}
	for path, before := range inputs {
		current, err := config.ReadPersistentFileSnapshot(configHome, path)
		if err != nil {
			return fmt.Errorf("%w: inspect protected adoption input: %w", domain.ErrPlanStale, err)
		}
		if !reflect.DeepEqual(current, before) {
			return config.OwnerMetadataError(path, "protected adoption input", "snapshot changed after assessment", snapshotFacts(before, current), domain.ErrPlanStale)
		}
	}
	source, err := cli.adoptionSource(ctx, execution.loaded)
	if err != nil {
		return fmt.Errorf("%w: inspect yard adoption source: %w", domain.ErrPlanStale, err)
	}
	if source != adoption.source {
		return fmt.Errorf("%w: yard adoption sealed source binding changed", domain.ErrPlanStale)
	}
	runtime, ok := execution.platform.(reconcileruntime.Runtime)
	if !ok {
		return domain.ErrPlanStale
	}
	actual, err := assessYardAdoption(ctx, runtime, source, adoption.initProven)
	if err != nil {
		return fmt.Errorf("%w: inspect yard adoption assessment: %w", domain.ErrPlanStale, err)
	}
	if actual.native != adoption.native || !maps.Equal(actual.metadata, adoption.metadata) || !maps.Equal(actual.projectBefore, adoption.projectBefore) {
		return fmt.Errorf("%w: yard adoption assessment changed", domain.ErrPlanStale)
	}
	return nil
}

func (adoption *initYardAdoption) apply(ctx context.Context, cli *CLI, execution *initExecution) error {
	runtime := execution.platform.(reconcileruntime.Runtime)
	writer, ok := runtime.Incus.(ports.ProjectAdopter)
	if !ok {
		return errors.New("native atomic project adoption is unavailable")
	}
	if err := adoption.check(ctx, cli, execution); err != nil {
		return err
	}
	if err := writer.AdoptProject(ctx, runtime.Yard.IncusProject, adoption.projectBefore, adoption.metadata); err != nil {
		return err
	}
	_, _, metadata, current, err := runtime.InspectYardAdoption(ctx)
	if err != nil {
		return fmt.Errorf("verify yard adoption: %w", err)
	}
	for key, value := range metadata {
		if current[key] != value {
			return fmt.Errorf("%w: adoption publication is incomplete", domain.ErrPlanStale)
		}
	}
	if !maps.Equal(metadata, adoption.metadata) {
		return fmt.Errorf("%w: adopted identity changed", domain.ErrPlanStale)
	}
	adoption.published = true
	return retireLegacyRecord(runtime.Yard)
}

func (adoption *initYardAdoption) binding() string {
	if adoption == nil {
		return ""
	}
	return appoperation.StateDigest(struct {
		Metadata, ProjectBefore          map[string]string
		Native, Source                   string
		InitProven                       bool
		Host, Registration, ImplicitHost config.PersistentFileSnapshot
		RegistrationPath                 string
	}{adoption.metadata, adoption.projectBefore, adoption.native, adoption.source, adoption.initProven, adoption.hostBefore, adoption.registrationBefore, adoption.implicitHostBefore, adoption.registrationPath})
}

func snapshotFacts(stored, current config.PersistentFileSnapshot) string {
	return fmt.Sprintf("stored exists=%t, mode=%04o, uid=%d, inode=%d; current exists=%t, mode=%04o, uid=%d, inode=%d; content omitted", stored.Exists, stored.Identity.Mode&0777, stored.Identity.UID, stored.Identity.Inode, current.Exists, current.Identity.Mode&0777, current.Identity.UID, current.Identity.Inode)
}
