package reconcileruntime

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

//go:embed project_metadata.py
var projectMetadataProgram string

type projectMetadataTarget struct {
	Root    string `json:"root"`
	Payload string `json:"payload"`
}
type projectMetadataObservation struct {
	Expected json.RawMessage `json:"expected"`
	Projects string          `json:"projects"`
}
type projectMetadataPlan struct {
	Targets []projectMetadataTarget `json:"targets"`
	projectMetadataObservation
	ProjectedBindings map[string]string `json:"projectedBindings,omitempty"`
}

// ProjectMetadataError reports only captured owner identity and a controlled reason.
// Guest stderr, metadata bytes and transport details never become diagnostics.
type ProjectMetadataError struct {
	ProjectID string
	Root      string
	Reason    string
	stale     bool
}

func (failure *ProjectMetadataError) Error() string {
	reason := "filesystem access failed; restore read/write access to the workspace and retry"
	path := failure.Root
	switch failure.Reason {
	case "missing_root":
		reason = "project root is missing; restore the registered project directory at this path"
	case "missing_source":
		path = filepath.Join(path, "src")
		reason = "source directory is missing; restore the project's source directory at this path"
	case "unsafe_path":
		reason = "root is not the canonical project path; restore the root path recorded by the authoritative owner registry"
	case "unsafe_root_path":
		reason = "root path is a symlink or has a non-directory parent; restore a real project directory at this path without symlink parents"
	case "unsafe_source_path":
		path = filepath.Join(path, "src")
		reason = "source path is a symlink or not a directory; restore the real source directory at this path"
	case "unsafe_root":
		reason = "root ownership is unsafe; chown this directory to the developer user (a legacy bind root may stay root-owned without world write), then rerun the operation"
	case "unsafe_source":
		path = filepath.Join(path, "src")
		reason = "source ownership is unsafe; chown this directory to the developer user (a legacy bind source may stay root-owned with the developer group and without world write), then rerun the operation"
	case "access_denied":
		reason = "the developer user cannot open this project's root, source or metadata; chown the unreadable entry to the developer user, then rerun the operation"
	case "unsafe_metadata_path", "metadata_type", "metadata_owner", "metadata_links", "metadata_size", "invalid_metadata":
		path = filepath.Join(path, ".subyard-meta.json")
		problem := map[string]string{
			"unsafe_metadata_path": "metadata is a symlink",
			"metadata_type":        "metadata is not a regular file",
			"metadata_owner":       "metadata belongs to another user",
			"metadata_links":       "metadata has hard links",
			"metadata_size":        "metadata exceeds 65536 bytes",
			"invalid_metadata":     "metadata is not valid project metadata",
		}[failure.Reason]
		reason = problem + "; move this entry out of the project root, then rerun the operation to recreate it from the owner record"
	case "conflicting_metadata":
		path = filepath.Join(path, ".subyard-meta.json")
		reason = "metadata names a different schema, projectId, name or mode than the owner record; if this directory belongs to this project, move this file out of the project root and rerun the operation to recreate it"
	case "stale_inputs", "scope_changed":
		reason = "captured workspace inputs changed; rerun the operation to capture a fresh plan"
	case "verification_failed":
		reason = "published metadata could not be verified; check workspace storage and concurrent writers, then rerun the operation"
	}
	if failure.ProjectID != "" {
		return fmt.Sprintf("project metadata repair refused for project %q at %q: %s", failure.ProjectID, path, reason)
	}
	return fmt.Sprintf("project metadata repair refused at %q: %s", path, reason)
}

func (failure *ProjectMetadataError) Unwrap() error {
	if failure.stale {
		return domain.ErrPlanStale
	}
	return nil
}

func metadataFailure(plan *projectMetadataPlan, output []byte) error {
	failure := &ProjectMetadataError{Root: "/srv/workspaces", Reason: "io_failure"}
	type detail struct {
		Reason string `json:"reason"`
		Target *int   `json:"target"`
		Stale  bool   `json:"stale"`
	}
	var envelope struct {
		Error  *detail  `json:"error"`
		Errors []detail `json:"errors"`
	}
	if len(output) > 1<<20 || json.Unmarshal(output, &envelope) != nil {
		return failure
	}
	details := envelope.Errors
	if envelope.Error != nil {
		if len(details) != 0 {
			return failure
		}
		details = []detail{*envelope.Error}
	} else if len(details) > len(plan.Targets) {
		return failure
	}
	if len(details) == 0 {
		return failure
	}
	causes := make([]error, 0, len(details))
	for _, detail := range details {
		if detail.Target == nil || *detail.Target < -1 || *detail.Target >= len(plan.Targets) {
			return failure
		}
		switch detail.Reason {
		case "missing_root", "missing_source", "unsafe_path", "unsafe_root_path", "unsafe_source_path", "unsafe_metadata_path", "unsafe_root", "unsafe_source", "access_denied", "metadata_type", "metadata_owner", "metadata_links", "metadata_size", "invalid_metadata", "conflicting_metadata", "stale_inputs", "scope_changed", "verification_failed", "io_failure":
		default:
			return failure
		}
		cause := &ProjectMetadataError{Root: "/srv/workspaces", Reason: detail.Reason, stale: detail.Stale}
		if index := *detail.Target; index >= 0 {
			cause.ProjectID = filepath.Base(plan.Targets[index].Root)
			// Legacy owner IDs have no length limit; keep even invalid long roots bounded.
			if len(cause.ProjectID) > 255 {
				cause.ProjectID = cause.ProjectID[:252] + "..."
			}
			cause.Root = filepath.Join("/srv/workspaces", cause.ProjectID)
		}
		causes = append(causes, cause)
	}
	return domain.CollectRefusals(causes...)
}

// HasMetadataRepair lets resource bring-up retain a bounded init dependency
// without retaining init's unconditional hook retry for an already-ready yard.
func (plan *ProjectHookPlan) HasMetadataRepair() bool {
	step := plan.MetadataOperationStep("")
	return step != nil && step.Decision != domain.StepSkip
}

func (runtime Runtime) prepareMetadataHookBindings(ctx context.Context) error {
	plan := runtime.HookPlan.metadata
	if runtime.RuntimePlan == nil || !runtime.HookPlan.HasMetadataRepair() {
		return nil
	}
	if err := runtime.CheckProfileRuntimePlan(ctx); err != nil {
		return err
	}
	var entries []struct {
		Metadata       json.RawMessage `json:"metadata"`
		RepairMetadata string          `json:"repairMetadata"`
	}
	if err := json.Unmarshal(plan.Expected, &entries); err != nil {
		return err
	}
	missing := []projectMetadataTarget{}
	for index, entry := range entries {
		if string(entry.Metadata) == "null" || entry.RepairMetadata == "rewrite" {
			missing = append(missing, plan.Targets[index])
		}
	}
	projection, err := json.Marshal(struct {
		Schema  int                     `json:"schema"`
		Missing []projectMetadataTarget `json:"missingMetadata"`
	}{1, missing})
	if err != nil {
		return err
	}
	projected := runtime
	projected.projectMetadataProjection = projection
	observations, err := projected.observeProfileRuntimes(ctx, runtime.RuntimePlan.definitions)
	if err != nil {
		return err
	}
	plan.ProjectedBindings = map[string]string{}
	for id, observed := range observations {
		current := runtime.RuntimePlan.current[id]
		binding := observed.HookBinding
		observed.HookBinding = current.HookBinding
		observed.RootCommand = current.RootCommand
		if observed != current {
			return fmt.Errorf("%w: metadata projection changed native runtime contract", domain.ErrPlanStale)
		}
		if current.HookBinding != "" {
			plan.ProjectedBindings[id] = binding
		}
	}
	return nil
}

func (runtime Runtime) verifyMetadataHookBindings(ctx context.Context) error {
	metadata := runtime.HookPlan.metadata
	if len(metadata.ProjectedBindings) == 0 {
		return nil
	}
	observations, err := runtime.observeProfileRuntimes(ctx, runtime.RuntimePlan.definitions)
	if err != nil {
		return err
	}
	for _, definition := range runtime.RuntimePlan.definitions {
		id := definition.Runtime.ActivationID
		expected, ok := metadata.ProjectedBindings[id]
		if !ok {
			continue
		}
		observed := observations[id]
		baseline := runtime.RuntimePlan.current[id]
		observed.HookBinding = baseline.HookBinding
		observed.RootCommand = baseline.RootCommand
		if observations[id].HookBinding != expected || observed != baseline {
			return fmt.Errorf("%w: native metadata repair projection did not match; native projection support and unchanged catalog are required", domain.ErrPlanStale)
		}
		for _, hook := range definition.Runtime.ProjectsChangedHooks {
			runtime.HookPlan.hookBindings[hook] = expected
		}
		approved := runtime.RuntimePlan.approved[id]
		approved.HookBinding = expected
		runtime.RuntimePlan.approved[id] = approved
		if resolved, ok := runtime.RuntimePlan.resolved[id]; ok {
			resolved.HookBinding = expected
			runtime.RuntimePlan.resolved[id] = resolved
		}
	}
	runtime.RuntimePlan.current = observations
	return nil
}

func (plan *ProjectHookPlan) MetadataOperationStep(target string) *domain.OperationStep {
	if plan == nil || plan.metadata == nil {
		return nil
	}
	decision, observed := domain.StepApply, "captured missing or drifted owner project metadata"
	if plan.conditional {
		decision, observed = domain.StepConditional, "guest metadata unavailable"
	} else if plan.approved.Projects == "" {
		decision, observed = domain.StepSkip, "intentionally stopped"
	} else {
		var entries []struct {
			Metadata       json.RawMessage `json:"metadata"`
			RepairRoot     bool            `json:"repairRoot"`
			RepairMetadata string          `json:"repairMetadata"`
		}
		if json.Unmarshal(plan.metadata.Expected, &entries) == nil {
			missing := false
			for _, entry := range entries {
				missing = missing || string(entry.Metadata) == "null" || entry.RepairRoot || entry.RepairMetadata != ""
			}
			if !missing {
				decision, observed = domain.StepSkip, "captured owner metadata already present"
			}
		}
	}
	return &domain.OperationStep{ID: "init.project-metadata", Target: fmt.Sprintf("%s:%d captured owner project roots", target, len(plan.metadata.Targets)), Observed: observed, Desired: "canonical metadata for every captured owner project root", Decision: decision,
		Preconditions: []string{"authoritative owner records and captured guest roots remain unchanged", "canonical roots are owned directories; existing metadata has matching identity"},
		Verify:        "all captured roots contain matching metadata; source and session files remain unchanged", Consequence: "restore missing metadata and repair captured metadata or root permission drift before installed hooks"}
}

// checkProjectMetadataScope binds the captured owner roots' identity and metadata
// content that the hooks consume. Unrelated siblings and working-tree entries are
// outside this guard.
func (runtime Runtime) checkProjectMetadataScope(ctx context.Context) error {
	hooks := runtime.HookPlan
	if hooks == nil || hooks.metadata == nil {
		return nil
	}
	captured := hooks.metadata.Expected
	if hooks.publishedMetadata != nil {
		captured = hooks.publishedMetadata
	}
	if len(captured) == 0 {
		return nil
	}
	observed, err := runtime.metadataRequest(ctx, "inspect", hooks.metadata)
	if refusal := new(ProjectMetadataError); !errors.Is(err, domain.ErrPlanStale) && errors.As(err, &refusal) && refusal.Reason != "io_failure" {
		// Captured targets passed inspection, so a target refusal now is a changed input.
		return fmt.Errorf("%w: captured project root or metadata changed: %w", domain.ErrPlanStale, err)
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(observed.Expected, captured) {
		return fmt.Errorf("%w: captured project root or metadata changed", domain.ErrPlanStale)
	}
	return nil
}

func (runtime Runtime) metadataRequest(ctx context.Context, mode string, plan *projectMetadataPlan) (projectMetadataObservation, error) {
	parsedUID, err := strconv.ParseUint(strconv.Itoa(runtime.Yard.DevUID), 10, 32)
	if err != nil {
		return projectMetadataObservation{}, fmt.Errorf("project metadata requires a UID in the uint32 range")
	}
	uid := uint32(parsedUID)
	payload, err := json.Marshal(struct {
		Mode string `json:"mode"`
		UID  uint32 `json:"uid"`
		*projectMetadataPlan
	}{mode, uid, plan})
	if err != nil {
		return projectMetadataObservation{}, err
	}
	callContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	user := uid
	if mode == "apply" && plan.needsPrivilegedMetadataPublication(runtime.Yard.DevUID) {
		user = 0
	}
	result, err := runtime.Executor.Exec(callContext, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName, ports.InstanceExecRequest{
		Command: []string{"python3", "-B", "-c", projectMetadataProgram}, Stdin: payload,
		User: user, Group: uid,
	})
	if result.ExitCode != 0 {
		return projectMetadataObservation{}, metadataFailure(plan, result.Stdout)
	}
	if err != nil {
		return projectMetadataObservation{}, metadataFailure(plan, nil)
	}
	var observation projectMetadataObservation
	if len(result.Stdout) > 1<<20 || json.Unmarshal(result.Stdout, &observation) != nil || !profileRuntimeDigest.MatchString(observation.Projects) || len(observation.Expected) == 0 {
		return observation, fmt.Errorf("invalid project metadata observation")
	}
	return observation, nil
}

// Only captured missing or stale-content metadata in a legacy bind wrapper can require root.
// The guest rechecks these exact facts before publishing a developer-owned file.
func (plan *projectMetadataPlan) needsPrivilegedMetadataPublication(uid int) bool {
	var entries []struct {
		Root           []uint64        `json:"root"`
		Metadata       json.RawMessage `json:"metadata"`
		RepairMetadata string          `json:"repairMetadata"`
	}
	if json.Unmarshal(plan.Expected, &entries) != nil || len(entries) != len(plan.Targets) {
		return false
	}
	for index, entry := range entries {
		var desired struct {
			Mode domain.ProjectMode `json:"mode"`
		}
		if json.Unmarshal([]byte(plan.Targets[index].Payload), &desired) == nil && desired.Mode == domain.ProjectBind &&
			(string(entry.Metadata) == "null" || entry.RepairMetadata == "rewrite") && len(entry.Root) >= 3 && entry.Root[1] == 0 && entry.Root[2] == uint64(uid) && entry.Root[0]&0o022 == 0 {
			return true
		}
	}
	return false
}

// PrepareProjectMetadata captures only authoritative owner records. Guest directories
// never authorize new targets. Stopped/absent guests retain bounded conditional targets.
func (runtime Runtime) PrepareProjectMetadata(ctx context.Context) error {
	hooks := runtime.HookPlan
	if hooks == nil || len(hooks.ownerProjects) == 0 {
		return nil
	}
	plan := &projectMetadataPlan{}
	for _, record := range hooks.ownerProjects {
		if err := record.Validate(record.ProjectID); err != nil {
			return fmt.Errorf("project metadata owner record: %w", err)
		}
		payload, err := application.ProjectMetadata(record, runtime.Yard.YardName)
		if err != nil {
			return err
		}
		plan.Targets = append(plan.Targets, projectMetadataTarget{filepath.Dir(record.YardPath), string(payload)})
	}
	hooks.metadata = plan
	if hooks.conditional || hooks.approved.Projects == "" {
		return nil
	}
	observation, err := runtime.metadataRequest(ctx, "inspect", plan)
	if err != nil {
		return err
	}
	plan.projectMetadataObservation = observation
	return runtime.prepareMetadataHookBindings(ctx)
}

func (runtime Runtime) repairProjectMetadata(ctx context.Context) error {
	hooks := runtime.HookPlan
	if hooks == nil || hooks.metadata == nil || hooks.metadataCompleted {
		return nil
	}
	plan := hooks.metadata
	if len(plan.Expected) == 0 {
		observed, err := runtime.metadataRequest(ctx, "inspect", plan)
		if err != nil {
			return err
		}
		plan.projectMetadataObservation = observed
	}
	if err := runtime.CheckProfileRuntimePlan(ctx); err != nil {
		return err
	}
	observed, err := runtime.metadataRequest(ctx, "apply", plan)
	if err != nil {
		return err
	}
	// The publisher verified every unchanged target fact; its readback is the
	// metadata that the following hook guards bind.
	hooks.publishedMetadata = observed.Expected
	if err := runtime.verifyMetadataHookBindings(ctx); err != nil {
		return err
	}
	hooks.metadataCompleted = true
	return nil
}
