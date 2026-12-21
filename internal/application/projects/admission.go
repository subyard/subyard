package projects

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/state"
)

// PreviewAdmission asks which identity a project source would get; it reserves
// nothing.
func (service Service) PreviewAdmission(
	ctx context.Context,
	loaded config.Loaded,
	store *state.FileStore,
	source string,
	mode domain.ProjectMode,
	requestedName string,
	explicit bool,
	workspaceNames ...string,
) (state.Admission, error) {
	if loaded.Context.AccessKind != domain.AccessRemote {
		if err := RequireRole(loaded); err != nil {
			return state.Admission{}, err
		}
		if store == nil {
			return state.Admission{}, errors.New("project store is required")
		}
		return store.PreviewAdmission(ctx, source, mode, requestedName, explicit, workspaceNames...)
	}
	explicitValue := "0"
	if explicit {
		explicitValue = "1"
	}
	output, err := service.OwnerState(ctx, loaded.Context, append([]string{
		"preview", source, string(mode), requestedName, explicitValue,
	}, workspaceNames...))
	if err != nil {
		return state.Admission{}, fmt.Errorf("preview project identity on owner: %w", err)
	}
	var response struct {
		ProjectID string                `json:"projectId"`
		Name      string                `json:"name"`
		Existing  *domain.ProjectRecord `json:"existing"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(output), &response); err != nil {
		return state.Admission{}, fmt.Errorf("decode owner project preview: %w", err)
	}
	if !domain.SafeProjectName(response.ProjectID) || response.Name != response.ProjectID {
		return state.Admission{}, errors.New("owner returned an invalid canonical project preview")
	}
	if response.Existing != nil && (mode == domain.ProjectSync || mode == domain.ProjectGit) {
		return state.Admission{}, errors.New("owner does not support independent project copies; update the owner runtime")
	}
	if response.Existing != nil {
		if err := response.Existing.Validate(response.ProjectID); err != nil {
			return state.Admission{}, fmt.Errorf("validate owner project preview: %w", err)
		}
		if response.Existing.Name != response.Name || response.Existing.Mode != mode {
			return state.Admission{}, errors.New("owner project preview does not match its admission")
		}
	}
	return state.Admission{
		ProjectID: response.ProjectID, Name: response.Name, Existing: response.Existing,
	}, nil
}

// Reserve admits the prepared project identity before the physical action.
func (service Service) Reserve(
	ctx context.Context,
	execution *Execution,
) error {
	if execution == nil || execution.Commit != CommitPut || execution.remoteCopy {
		return nil
	}
	if execution.CloneUnborn {
		if err := service.CheckSource(ctx, execution); err != nil {
			return err
		}
	}
	if execution.Loaded.Context.AccessKind == domain.AccessRemote {
		return service.reserveOnOwner(ctx, execution)
	}
	admission, err := execution.Store.Admit(
		ctx, execution.OperationID, execution.Record.HostPath, execution.Record.Mode,
		execution.RequestedName, execution.ExplicitName, execution.WorkspaceNames...,
	)
	if err != nil {
		return fmt.Errorf("reserve project identity: %w", err)
	}
	stale := admission.ProjectID != execution.Record.ProjectID ||
		admission.Name != execution.Record.Name ||
		(admission.Existing == nil) != (execution.PreviewExisting == nil)
	if !stale && admission.Existing != nil {
		stale = *admission.Existing != *execution.PreviewExisting
	}
	if stale && execution.automaticCopy() && admission.Reservation != nil && admission.Existing == nil {
		execution.setCopyIdentity(admission.ProjectID, admission.Name)
		stale = false
	}
	if stale {
		if admission.Reservation != nil {
			_ = execution.Store.AbortAdmission(ctx, admission.Reservation.OperationID)
		}
		return fmt.Errorf("%w: project identity changed after confirmation", domain.ErrPlanStale)
	}
	execution.Reservation = admission.Reservation
	return nil
}

func (service Service) reserveOnOwner(
	ctx context.Context,
	execution *Execution,
) error {
	if execution == nil || execution.Commit != CommitPut ||
		execution.Loaded.Context.AccessKind != domain.AccessRemote {
		return nil
	}
	explicit := "0"
	if execution.ExplicitName {
		explicit = "1"
	}
	output, err := service.OwnerState(ctx, execution.Loaded.Context, append([]string{
		"reserve", execution.OperationID, execution.Record.HostPath,
		string(execution.Record.Mode), execution.RequestedName, explicit,
	}, execution.WorkspaceNames...))
	if err != nil {
		return fmt.Errorf("reserve project identity on owner: %w", err)
	}
	var response struct {
		ProjectID string                `json:"projectId"`
		Name      string                `json:"name"`
		Reserved  bool                  `json:"reserved"`
		Existing  *domain.ProjectRecord `json:"existing"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(output), &response); err != nil {
		return fmt.Errorf("decode owner project reservation: %w", err)
	}
	if response.Existing == nil && !response.Reserved {
		return errors.New("owner returned neither an existing project nor a reservation")
	}
	if response.Existing != nil && (execution.Record.Mode == domain.ProjectSync || execution.Record.Mode == domain.ProjectGit) {
		return errors.New("owner does not support independent project copies; update the owner runtime")
	}
	if response.Existing != nil {
		if err := response.Existing.Validate(response.ProjectID); err != nil ||
			response.Existing.ProjectID != response.ProjectID ||
			response.Existing.Name != response.Name {
			if err == nil {
				err = errors.New("owner project identity does not match its admission")
			}
			return fmt.Errorf("validate owner project admission: %w", err)
		}
		if response.Existing.Mode != execution.Record.Mode {
			return errors.New("owner project admission returned a different mode")
		}
	} else if !domain.SafeProjectName(response.ProjectID) ||
		response.ProjectID != response.Name {
		if response.Reserved {
			_, _ = service.OwnerState(ctx, execution.Loaded.Context, []string{
				"abort", execution.OperationID,
			})
		}
		return errors.New("owner returned an invalid canonical project identity")
	}
	stale := response.ProjectID != execution.Record.ProjectID ||
		response.Name != execution.Record.Name ||
		(response.Existing == nil) != (execution.PreviewExisting == nil)
	if !stale && response.Existing != nil {
		stale = *response.Existing != *execution.PreviewExisting
	}
	if stale && execution.automaticCopy() && response.Reserved && response.Existing == nil {
		execution.setCopyIdentity(response.ProjectID, response.Name)
		stale = false
	}
	if stale {
		if response.Reserved {
			_, _ = service.OwnerState(ctx, execution.Loaded.Context, []string{
				"abort", execution.OperationID,
			})
		}
		return fmt.Errorf("%w: project identity changed after confirmation", domain.ErrPlanStale)
	}
	if execution.Reservation != nil {
		if err := execution.Store.AbortAdmission(
			ctx, execution.Reservation.OperationID,
		); err != nil {
			if response.Reserved {
				_, _ = service.OwnerState(ctx, execution.Loaded.Context, []string{
					"abort", execution.OperationID,
				})
			}
			return fmt.Errorf("release controller project reservation: %w", err)
		}
		execution.Reservation = nil
	}
	execution.RemoteReserved = response.Reserved
	return nil
}

// Commit registers or removes the project after the physical action.
func (service Service) Commit(ctx context.Context, execution *Execution) error {
	if execution != nil && execution.remoteCopy {
		return nil
	}
	switch execution.Commit {
	case CommitNone:
		return nil
	case CommitPut:
		if execution.Loaded.Context.AccessKind == domain.AccessRemote {
			action := "upsert"
			arguments := []string{
				action, execution.Record.ProjectID, execution.Record.Name,
				string(execution.Record.Mode), execution.Record.Target,
				execution.Record.HostPath, execution.Record.ImportedAt,
				fmt.Sprint(execution.Record.IdentityVersion),
			}
			if execution.RemoteReserved {
				arguments[0] = "finalize"
				arguments = append(
					[]string{"finalize", execution.OperationID},
					arguments[1:]...,
				)
			}
			if _, err := service.OwnerState(
				ctx, execution.Loaded.Context, arguments,
			); err != nil {
				return errors.New("physical operation completed, but owner project state was not updated; re-run the command")
			}
			execution.RemoteReserved = false
			if err := service.Owners.Invalidate(execution.Loaded); err != nil {
				return fmt.Errorf("owner state updated, but inventory invalidation failed: %w", err)
			}
			if err := execution.Store.Delete(ctx, execution.Record.ProjectID); err != nil &&
				!errors.Is(err, state.ErrNotFound) {
				return fmt.Errorf("owner state updated, but obsolete controller state cleanup failed: %w", err)
			}
			if execution.Reservation != nil {
				if err := execution.Store.AbortAdmission(
					ctx, execution.Reservation.OperationID,
				); err != nil {
					return fmt.Errorf("owner state updated, but controller reservation cleanup failed: %w", err)
				}
				execution.Reservation = nil
			}
			if err := service.Owners.CleanupObsoleteProjectState(
				ctx, execution.Loaded, execution.Record.ProjectID,
			); err != nil {
				return fmt.Errorf("owner state updated, but obsolete controller state cleanup failed: %w", err)
			}
			return nil
		}
		if execution.Reservation != nil {
			if err := execution.Store.FinalizeOperation(
				ctx, execution.Reservation.OperationID, execution.Record,
			); err != nil {
				return err
			}
			execution.Reservation = nil
			return nil
		}
		return execution.Store.Put(ctx, execution.Record)
	case CommitDelete:
		if execution.Loaded.Context.AccessKind == domain.AccessRemote {
			sourceKey := execution.Record.SourceKey
			if sourceKey == "" && execution.Record.HostPath != "" {
				sourceKey = state.SourceKey(execution.Record.HostPath)
			}
			if code := service.ForwardOwnerState(ctx, execution.Loaded.Context,
				[]string{
					"remove", execution.Record.ProjectID, sourceKey,
				}); code != 0 {
				return errors.New("physical removal completed, but owner project state was not updated; re-run the command")
			}
			if err := service.Owners.Invalidate(execution.Loaded); err != nil {
				return fmt.Errorf("owner state updated, but inventory invalidation failed: %w", err)
			}
			if err := execution.Store.Delete(ctx, execution.Record.ProjectID); err != nil &&
				!errors.Is(err, state.ErrNotFound) {
				return fmt.Errorf("owner state updated, but obsolete controller state cleanup failed: %w", err)
			}
			if err := service.Owners.CleanupObsoleteProjectState(
				ctx, execution.Loaded, execution.Record.ProjectID,
			); err != nil {
				return fmt.Errorf("owner state updated, but obsolete controller state cleanup failed: %w", err)
			}
			return nil
		}
		return execution.Store.Delete(ctx, execution.Record.ProjectID)
	default:
		return errors.New("unknown project commit")
	}
}

// Abort releases an admission that was not committed.
func (service Service) Abort(ctx context.Context, execution *Execution) {
	if execution == nil {
		return
	}
	if execution.RemoteReserved {
		_, _ = service.OwnerState(
			ctx, execution.Loaded.Context,
			[]string{"abort", execution.OperationID},
		)
		execution.RemoteReserved = false
	}
	if execution.Reservation != nil && execution.Store != nil {
		_ = execution.Store.AbortAdmission(ctx, execution.Reservation.OperationID)
		execution.Reservation = nil
	}
}
