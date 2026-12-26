package setup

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

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/application/teardown"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/safefs"
	"github.com/Subyard/Subyard/internal/uninstall"
)

// yardAdoption is the assessed registration of an existing unmarked yard.
type yardAdoption struct {
	Metadata, ProjectBefore map[string]string
	instanceUUID            string
	native, source          string
	// initProven says a legacy record proves an earlier initialization.
	initProven         bool
	published          bool
	hostBefore         config.PersistentFileSnapshot
	RegistrationPath   string
	registrationBefore config.PersistentFileSnapshot
	implicitHostBefore config.PersistentFileSnapshot
}

func (execution *Execution) Adopting() bool { return execution.Adoption != nil }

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
		stored.InstanceUUID != instanceUUID ||
		stored.Context.IncusProject != yard.IncusProject || stored.Context.YardInstanceName != yard.YardInstanceName ||
		stored.Context.Paths.ConfigHome != yard.Paths.ConfigHome || stored.Context.Paths.DataHome != yard.Paths.DataHome {
		return errors.New("it belongs to another owner or instance")
	}
	return nil
}

// PrepareAdoption assesses registration of an existing unmarked project.
// Only --adopt requests it, except that ordinary plain init also registers a
// yard whose legacy record proves its earlier initialization.
func (service *Service) PrepareAdoption(ctx context.Context, execution *Execution, request Request, ordinary bool) error {
	runtime, ok := execution.Platform.(Platform)
	if !ok {
		if request.Adopt {
			return errors.New("yard adoption requires native local assessment")
		}
		return nil
	}
	if request.Mode == Configs {
		return nil
	}
	yard := execution.Loaded.Context
	state, err := runtime.ReconcileState(ctx)
	if err != nil {
		if request.Adopt {
			return fmt.Errorf("yard adoption needs read-only native access: %w", err)
		}
		return nil
	}
	record, recordErr := config.ReadOptionalFileSnapshot(yard.Paths.ConfigHome, teardown.LegacyRecordPath(yard))
	mark := state.ProjectConfig["user.subyard.installation"]
	if registered := !state.ProjectFound || mark == "1" || mark == domain.AdoptedInstallation; registered && (!request.Adopt || service.Migrated) {
		_, missing := os.Lstat(teardown.LegacyRecordPath(yard))
		execution.LegacyLeftover = ordinary && !errors.Is(missing, os.ErrNotExist)
		return nil
	}
	local := request.Mode == Reconcile && request.Profile == "" && execution.Bootstrap == nil && yard.AccessKind == domain.AccessLocal
	if recordErr == nil && record.Exists {
		recordErr = checkLegacyRecord(record, yard, execution.HostID, state.Instance.Config["volatile.uuid"])
	}
	proven := recordErr == nil && record.Exists
	if !request.Adopt && (!proven || !ordinary || !local) {
		reason := "existing project " + yard.IncusProject + " is not registered to this installation"
		if proven {
			return fmt.Errorf("%s; run yard -Y %s init first to register it", reason, yard.YardName)
		}
		if recordErr != nil {
			reason += "; its legacy record " + teardown.LegacyRecordPath(yard) + " does not prove an earlier initialization: " + recordErr.Error()
		}
		return fmt.Errorf("%s; use yard -Y %s init --adopt to assess registration and initialization together", reason, yard.YardName)
	}
	if !local {
		return errors.New("yard adoption permits only local plain init; reset, configs and profile expansion are not authorized")
	}
	if execution.HostIDPending {
		return errors.New("yard adoption requires the existing protected owner HostID")
	}
	path, err := settings.ScalarPath(execution.Loaded, config.ScopeYard)
	if err != nil {
		return err
	}
	_ = safefs.RepairPath(path, 0o077)
	registration, err := config.ReadPersistentFileSnapshot(yard.Paths.ConfigHome, path)
	if err != nil {
		return fmt.Errorf("yard adoption cannot inspect the protected local yard registration: %w", err)
	}
	var implicitHost config.PersistentFileSnapshot
	if !registration.Exists && yard.YardName == "default" {
		// Published historical default init reads host config without creating a yard
		// registration. Bind that genuine protected source and the yard's absence;
		// an unsafe or unreadable explicit record must never select this fallback.
		_ = safefs.RepairPath(filepath.Join(yard.Paths.ConfigHome, "config.env"), 0o077)
		implicitHost, err = config.ReadPersistentFileSnapshot(yard.Paths.ConfigHome, filepath.Join(yard.Paths.ConfigHome, "config.env"))
		if err != nil {
			return fmt.Errorf("yard adoption cannot inspect the protected implicit-default host configuration: %w", err)
		}
		if !implicitHost.Exists {
			return config.OwnerMetadataError(filepath.Join(yard.Paths.ConfigHome, "config.env"), "implicit-default host configuration", "source is missing (observed metadata unavailable); required existing protected mode0600 host configuration", "", nil)
		}
		if mode := implicitHost.Identity.Mode & 0777; mode&0o077 != 0 {
			return config.OwnerMetadataError(filepath.Join(yard.Paths.ConfigHome, "config.env"), "implicit-default host configuration", fmt.Sprintf("requires existing private host configuration; observed mode=%04o, required no group or other access", mode), "", nil)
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
	persistedEnv := make(map[string]string, len(service.BaseEnvironment))
	for name, value := range service.BaseEnvironment {
		persistedEnv[name] = value
	}
	for name, trace := range execution.Loaded.Settings {
		delete(persistedEnv, name)
		for _, alias := range trace.Aliases {
			delete(persistedEnv, alias)
		}
	}
	persisted, err := config.Load(config.LoadOptions{Catalog: &service.Catalog, RepositoryRoot: service.RepositoryRoot, OperatorHome: yard.Paths.OperatorHome, YardName: yard.YardName, Environment: persistedEnv})
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(persisted.Context, execution.Loaded.Context) {
		return errors.New("yard adoption refuses temporary owner identity overrides; persist the intended configuration first")
	}

	for name, trace := range execution.Loaded.Settings {
		if persisted.Settings[name].EffectiveValue != trace.EffectiveValue {
			return fmt.Errorf("yard adoption refuses temporary %s override; persist the intended configuration first", name)
		}
	}

	source, err := service.AdoptionSource(ctx, execution.Loaded)
	if err != nil {
		return err
	}
	adoption, err := assessYardAdoption(ctx, runtime, yard, source, proven)
	if err != nil {
		return err
	}
	hostBefore, err := config.ReadPersistentFileSnapshot(yard.Paths.ConfigHome, configsync.HostIDPath(yard.Paths.ConfigHome))
	if err != nil {
		return fmt.Errorf("protected owner HostID inspection during yard adoption: %w", err)
	}
	if !hostBefore.Exists {
		return config.OwnerMetadataError(configsync.HostIDPath(yard.Paths.ConfigHome), "protected owner HostID", "source is missing during yard adoption", "observed HostID unavailable", nil)
	}
	if hostBefore.Identity.Mode&0o077 != 0 {
		return config.OwnerMetadataError(configsync.HostIDPath(yard.Paths.ConfigHome), "protected owner HostID", fmt.Sprintf("unsafe mode during yard adoption; observed mode=%04o, required no group or other access", hostBefore.Identity.Mode&0777), "", nil)
	}
	if strings.TrimSpace(string(hostBefore.Content)) != execution.HostID {
		return config.OwnerMetadataError(configsync.HostIDPath(yard.Paths.ConfigHome), "protected owner HostID", "HostID changed during yard adoption", "", nil)
	}
	adoption.hostBefore = hostBefore
	adoption.RegistrationPath = path
	adoption.registrationBefore = registration
	adoption.implicitHostBefore = implicitHost
	execution.Adoption = adoption
	return nil
}

func assessYardAdoption(ctx context.Context, runtime Platform, yard domain.Context, source string, initProven bool) (*yardAdoption, error) {
	state, resources, metadata, projectBefore, err := runtime.InspectYardAdoption(ctx, initProven)
	if err != nil {
		return nil, err
	}
	projects, err := runtime.YardAdoptionProjects(ctx, state.Instance)
	if err != nil {
		return nil, err
	}
	epoch, err := uninstall.ReadOwnerEpoch(yard.Paths.DataHome)
	if err != nil {
		return nil, err
	}
	native := appoperation.StateDigest(struct {
		State     ports.ReconcileState
		Resources []ports.TeardownResource
		Projects  []domain.ProjectRecord
		Epoch     uint64
	}{state, resources, projects, epoch})
	return &yardAdoption{Metadata: metadata, ProjectBefore: projectBefore, instanceUUID: state.Instance.Config["volatile.uuid"], native: native, source: source, initProven: initProven}, nil
}

func (adoption *yardAdoption) Check(ctx context.Context, service *Service, execution *Execution) error {
	if adoption == nil || adoption.published {
		return nil
	}
	configHome := execution.Loaded.Context.Paths.ConfigHome
	inputs := map[string]config.PersistentFileSnapshot{configsync.HostIDPath(configHome): adoption.hostBefore, adoption.RegistrationPath: adoption.registrationBefore}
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
	source, err := service.AdoptionSource(ctx, execution.Loaded)
	if err != nil {
		return fmt.Errorf("%w: inspect yard adoption source: %w", domain.ErrPlanStale, err)
	}
	if source != adoption.source {
		return fmt.Errorf("%w: yard adoption sealed source binding changed", domain.ErrPlanStale)
	}
	runtime, ok := execution.Platform.(Platform)
	if !ok {
		return domain.ErrPlanStale
	}
	actual, err := assessYardAdoption(ctx, runtime, execution.Loaded.Context, source, adoption.initProven)
	if err != nil {
		return fmt.Errorf("%w: inspect yard adoption assessment: %w", domain.ErrPlanStale, err)
	}
	if actual.native != adoption.native || !maps.Equal(actual.Metadata, adoption.Metadata) || !maps.Equal(actual.ProjectBefore, adoption.ProjectBefore) {
		return fmt.Errorf("%w: yard adoption assessment changed", domain.ErrPlanStale)
	}
	return nil
}

func (adoption *yardAdoption) Apply(ctx context.Context, service *Service, execution *Execution) error {
	runtime := execution.Platform.(Platform)
	writer, ok := runtime.Instances().(ports.ProjectAdopter)
	if !ok {
		return errors.New("native atomic project adoption is unavailable")
	}
	if err := adoption.Check(ctx, service, execution); err != nil {
		return err
	}
	if err := writer.AdoptProject(ctx, execution.Loaded.Context.IncusProject, adoption.ProjectBefore, adoption.Metadata); err != nil {
		return err
	}
	_, _, metadata, current, err := runtime.InspectYardAdoption(ctx, false)
	if err != nil {
		return fmt.Errorf("verify yard adoption: %w", err)
	}
	for key, value := range metadata {
		if current[key] != value {
			return fmt.Errorf("%w: adoption publication is incomplete", domain.ErrPlanStale)
		}
	}
	if !maps.Equal(metadata, adoption.Metadata) {
		return fmt.Errorf("%w: adopted identity changed", domain.ErrPlanStale)
	}
	adoption.published = true
	return teardown.RetireLegacyRecord(execution.Loaded.Context)
}

func (adoption *yardAdoption) binding() string {
	if adoption == nil {
		return ""
	}
	return appoperation.StateDigest(struct {
		Metadata, ProjectBefore          map[string]string
		Native, Source                   string
		InitProven                       bool
		Host, Registration, ImplicitHost config.PersistentFileSnapshot
		RegistrationPath                 string
	}{adoption.Metadata, adoption.ProjectBefore, adoption.native, adoption.source, adoption.initProven, adoption.hostBefore, adoption.registrationBefore, adoption.implicitHostBefore, adoption.RegistrationPath})
}

func snapshotFacts(stored, current config.PersistentFileSnapshot) string {
	return fmt.Sprintf("stored exists=%t, mode=%04o, uid=%d, inode=%d; current exists=%t, mode=%04o, uid=%d, inode=%d; content omitted", stored.Exists, stored.Identity.Mode&0777, stored.Identity.UID, stored.Identity.Inode, current.Exists, current.Identity.Mode&0777, current.Identity.UID, current.Identity.Inode)
}
