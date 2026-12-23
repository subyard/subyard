package projects

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/state"
)

// Bind captures the owner registration of a prepared execution and rechecks
// the project role there.
func (service Service) Bind(ctx context.Context, execution *Execution, command string) error {
	execution.RequiresProjects = CommandRequiresProjects(command)
	execution.RequiresActiveTarget = slices.Contains([]string{"sync", "bind", "clone", "up"}, command)
	err := service.CaptureOwner(ctx, execution)
	if err == nil && execution.Loaded.Context.AccessKind == domain.AccessRemote {
		err = service.RecheckRole(ctx, execution)
	}
	return err
}

// Approve fixes the inputs of a prepared execution before its assessment.
func (service Service) Approve(execution *Execution) error {
	approved := execution.Record
	execution.recordApproved = &approved
	if execution.Loaded.Context.AccessKind != domain.AccessLocal {
		return nil
	}
	var err error
	execution.Inputs, err = service.CaptureInputs(execution.Loaded)
	if err != nil {
		return err
	}
	if execution.SecretPath == "" {
		return nil
	}
	info, err := os.Lstat(execution.SecretPath)
	if err != nil {
		return err
	}
	execution.secretIdentity, err = service.FileIdentity(execution.SecretPath, info)
	return err
}

// CommandRequiresProjects reports whether a command needs a yard that accepts
// work projects.
func CommandRequiresProjects(name string) bool {
	switch name {
	case "sync", "bind", "clone", "code", "shell", "up":
		return true
	default:
		return false
	}
}

// Import is a sync or bind of a host directory.
type Import struct{ Path, Target, Yard, Name string }

// PrepareImport prepares a sync or bind, as name says.
func (service Service) PrepareImport(
	ctx context.Context,
	loaded config.Loaded,
	name string,
	request Import,
) (*Execution, error) {
	path, requestedTarget, targetYard, requestedName := request.Path, request.Target, request.Yard, request.Name
	if name == "bind" && loaded.Context.AccessKind == domain.AccessRemote {
		return nil, errors.New("bind is host-local - use sync or clone")
	}
	hostPath := path
	if !filepath.IsAbs(hostPath) {
		hostPath = filepath.Join(service.WorkingDir, hostPath)
	}
	hostPath, err := filepath.EvalSymlinks(hostPath)
	if err != nil {
		return nil, fmt.Errorf("resolve project path: %w", err)
	}
	hostPath, err = filepath.Abs(hostPath)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(hostPath)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("not a directory: %s", path)
	}
	projectName := filepath.Base(hostPath)
	explicitName := requestedName != ""
	if explicitName {
		projectName = requestedName
	}
	if !domain.SafeProjectName(projectName) {
		return nil, domain.UsageError{Cause: fmt.Errorf(
			"invalid project name %q; choose a safe name with --name", projectName,
		)}
	}
	selected, err := service.RouteSource(ctx, loaded.Context, hostPath, targetYard)
	if err != nil {
		return nil, err
	}
	selectedLoaded, err := service.Activate(selected, loaded, true)
	if err != nil {
		return nil, err
	}
	if name == "bind" && selectedLoaded.Context.AccessKind == domain.AccessRemote {
		return nil, errors.New("bind is host-local - use sync or clone")
	}
	if requestedTarget != "" {
		if err := ValidateTarget(service.RepositoryRoot, selectedLoaded, requestedTarget); err != nil {
			return nil, err
		}
	}
	store, err := state.NewFileStore(selectedLoaded.Context.Paths.StateDir)
	if err != nil {
		return nil, err
	}
	mode := domain.ProjectMode(name)
	operationID := service.OperationID()
	admission, err := service.PreviewAdmission(
		ctx, selectedLoaded, store, hostPath, mode, projectName, explicitName,
	)
	if err != nil {
		return nil, err
	}
	exists := admission.Existing != nil
	target := requestedTarget
	if target == "" && exists {
		target = admission.Existing.Target
	}
	if target == "" {
		target = "yard"
	}
	if err := ValidateTarget(service.RepositoryRoot, selectedLoaded, target); err != nil {
		if admission.Reservation != nil {
			_ = store.AbortAdmission(ctx, admission.Reservation.OperationID)
		}
		return nil, err
	}
	store, err = OpenPreparationStore(ctx, selectedLoaded.Context)
	if err != nil {
		return nil, err
	}
	if selectedLoaded.Context.AccessKind != domain.AccessRemote {
		// Selection admission precedes legacy migration. Capture the authoritative
		// consent baseline afterward so our own migration cannot make it stale.
		admission, err = service.PreviewAdmission(ctx, selectedLoaded, store, hostPath, mode, projectName, explicitName)
		if err != nil {
			return nil, err
		}
		exists = admission.Existing != nil
		target = requestedTarget
		if target == "" && exists {
			target = admission.Existing.Target
		}
		if target == "" {
			target = "yard"
		}
		if err := ValidateTarget(service.RepositoryRoot, selectedLoaded, target); err != nil {
			return nil, err
		}
	}
	record := domain.ProjectRecord{
		Schema: 1, IdentityVersion: 2, ProjectID: admission.ProjectID, Name: admission.Name,
		HostPath: hostPath, SourceKey: state.SourceKey(hostPath),
		YardPath: state.YardPath(admission.ProjectID),
		Mode:     mode, SSHHost: selectedLoaded.Context.SSHHost,
		ImportedAt: time.Now().UTC().Format(time.RFC3339), Target: target,
	}
	if exists {
		record.IdentityVersion = admission.Existing.IdentityVersion
		record.ImportedAt = admission.Existing.ImportedAt
		record.RegistrySource = admission.Existing.RegistrySource
	}
	if target != "yard" {
		record.Profile = target
	}
	var bindSource os.FileInfo
	if mode == domain.ProjectBind {
		bindSource = info
	}
	return &Execution{
		Loaded: selectedLoaded, Environment: Snapshot(record, exists),
		Record: record, Store: store, Commit: CommitPut,
		Reservation: admission.Reservation, OperationID: operationID, bindSourceBefore: bindSource,
		ExplicitName: explicitName, RequestedName: projectName,
		PreviewExisting: admission.Existing,
	}, nil
}

// Clone is a clone of a git source.
type Clone struct {
	URL, Name, Target, Yard string
	ExplicitName            bool
}

// PrepareClone prepares a clone in the yard that receives the source.
func (service Service) PrepareClone(
	ctx context.Context,
	loaded config.Loaded,
	request Clone,
) (*Execution, error) {
	url, name, target, targetYard, explicitName := request.URL, request.Name, request.Target, request.Yard, request.ExplicitName
	if name == "" {
		name = strings.TrimSuffix(filepath.Base(url), ".git")
	}
	if !domain.SafeProjectName(name) {
		return nil, domain.UsageError{Cause: fmt.Errorf("invalid project name %q; choose a safe name with --name", name)}
	}
	selected, err := service.RouteSource(ctx, loaded.Context, url, targetYard)
	if err != nil {
		return nil, err
	}
	selectedLoaded, err := service.Activate(selected, loaded, true)
	if err != nil {
		return nil, err
	}
	if err := ValidateTarget(service.RepositoryRoot, selectedLoaded, target); err != nil {
		return nil, err
	}
	store, err := OpenPreparationStore(ctx, selectedLoaded.Context)
	if err != nil {
		return nil, err
	}
	operationID := service.OperationID()
	admission, err := service.PreviewAdmission(
		ctx, selectedLoaded, store, url, domain.ProjectGit, name, explicitName,
	)
	if err != nil {
		return nil, err
	}
	record := domain.ProjectRecord{
		Schema: 1, IdentityVersion: 2, ProjectID: admission.ProjectID, Name: admission.Name,
		HostPath: url, SourceKey: state.SourceKey(url),
		YardPath: state.YardPath(admission.ProjectID),
		Mode:     domain.ProjectGit, SSHHost: selectedLoaded.Context.SSHHost,
		ImportedAt: time.Now().UTC().Format(time.RFC3339), Target: target,
	}
	if target != "yard" {
		record.Profile = target
	}
	return &Execution{
		Loaded: selectedLoaded, Environment: Snapshot(record, false),
		Record: record, Store: store, Commit: CommitPut,
		Reservation: admission.Reservation, OperationID: operationID,
		ExplicitName: explicitName, RequestedName: name,
		PreviewExisting: admission.Existing,
	}, nil
}

// PrepareInventory collects the profiles that the yard's projects need.
func (service Service) PrepareInventory(
	ctx context.Context,
	loaded config.Loaded,
) (*Execution, error) {
	if loaded.Environment["ALLOWS_PROJECTS"] == "false" {
		store, err := state.OpenProjectsReadOnly(loaded.Context.Paths.StateDir)
		if err != nil {
			return nil, err
		}
		records, err := store.List(ctx)
		if err != nil {
			return nil, err
		}
		if len(records) != 0 {
			return nil, errors.New("selected yard role does not accept work projects; remove existing projects before init or provision")
		}
		return &Execution{Loaded: loaded,
			Environment: map[string]string{"SUBYARD_PROJECT_PROFILES": ""}}, nil
	}
	store, err := state.OpenProjectsReadOnly(loaded.Context.Paths.StateDir)
	if err != nil {
		return nil, err
	}
	records, err := store.List(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	profiles := make([]string, 0)
	for _, record := range records {
		profile := record.Profile
		if profile == "" && record.Target != "" && record.Target != "yard" {
			profile = record.Target
		}
		if profile != "" && domain.SafeName(profile) && !seen[profile] {
			seen[profile] = true
			profiles = append(profiles, profile)
		}
	}
	return &Execution{
		Loaded:      loaded,
		Environment: map[string]string{"SUBYARD_PROJECT_PROFILES": strings.Join(profiles, " ")},
	}, nil
}

// Existing is a command on a registered project.
type Existing struct {
	Command, Selector string
	// Explicit keeps the resolution in the selected yard.
	Explicit, ReadOnly bool
	Soft, Rebuild      bool
}

// PrepareExisting resolves the project and makes its yard the selected one.
func (service Service) PrepareExisting(
	ctx context.Context,
	loaded config.Loaded,
	request Existing,
) (*Execution, error) {
	name := request.Command
	revalidate := name != "shell" && name != "info"
	readOnlyProject := request.ReadOnly || name == "remove" || name == "up" || name == "down" || name == "export"
	match, err := service.ResolveForCommand(
		ctx, loaded, request.Selector, request.Explicit, revalidate, true,
	)
	if err != nil {
		return nil, err
	}
	selectedLoaded, err := service.Activate(match.Yard, loaded, CommandRequiresProjects(name))
	if err != nil {
		return nil, err
	}
	if name == "up" && match.Record.Target != "" {
		if err := ValidateTarget(service.RepositoryRoot, selectedLoaded, match.Record.Target); err != nil {
			return nil, err
		}
	}
	yardIdentity := ""
	if name == "code" {
		yardIdentity, err = owners.CanonicalYardIdentity(selectedLoaded)
		if err != nil {
			return nil, err
		}
	}
	var store *state.FileStore
	if readOnlyProject || selectedLoaded.Context.AccessKind == domain.AccessRemote {
		readOnlyStore, storeErr := state.OpenProjectsReadOnly(selectedLoaded.Context.Paths.StateDir)
		if storeErr != nil {
			return nil, storeErr
		}
		store = readOnlyStore.Files
	} else {
		store, err = state.OpenProjects(ctx, selectedLoaded.Context.Paths.StateDir)
	}
	if err != nil {
		return nil, err
	}
	execution := &Execution{
		Loaded: selectedLoaded, YardIdentity: yardIdentity,
		Environment: Snapshot(match.Record, true),
		Record:      match.Record, Store: store, OperationID: service.OperationID(),
	}
	before := match.Record
	if selectedLoaded.Context.AccessKind == domain.AccessLocal {
		before, err = store.GetReadOnly(ctx, match.Record.ProjectID)
		if err != nil {
			return nil, err
		}
	}
	execution.recordBefore = &before
	if name == "remove" {
		execution.Commit = CommitDelete
		execution.Environment["SUBYARD_PROJECT_REMOVE_SOFT"] = flag(request.Soft)
	}
	if name == "up" {
		execution.Environment["SUBYARD_PROJECT_REBUILD"] = flag(request.Rebuild)
		if selectedLoaded.Context.AccessKind != domain.AccessRemote && match.Record.Target != "" && match.Record.Target != "yard" {
			execution.Profile, execution.SecretPath, err = LoadEnvironmentProfile(
				service.RepositoryRoot, match.Record.Target, selectedLoaded.Environment,
			)
			if err != nil {
				return nil, err
			}
			execution.HostLinks = strings.Split(selectedLoaded.Environment["HOST_LINKS"], "\n")
		}
	}
	return execution, nil
}

func flag(set bool) string {
	if set {
		return "1"
	}
	return "0"
}

// OpenPreparationStore opens the store a preparation may read and migrate.
func OpenPreparationStore(ctx context.Context, yard domain.Context) (*state.FileStore, error) {
	if yard.AccessKind == domain.AccessRemote {
		// Canonical routing may be removed concurrently. Preparation must not
		// recreate it or migrate controller records before taking the host lock.
		return state.NewFileStore(yard.Paths.StateDir)
	}
	return state.OpenProjects(ctx, yard.Paths.StateDir)
}
