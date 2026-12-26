package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

const teardownOwnerUser = "SUBYARD_TEARDOWN_DEV_USER"
const teardownOwnerUID = "SUBYARD_TEARDOWN_DEV_UID"
const teardownOwnerProfiles = "SUBYARD_TEARDOWN_ENVIRONMENT_PROFILES"

func (service *teardownService) bindTeardownOwner(ctx context.Context, loaded config.Loaded, execution *teardownExecution) error {
	instance, err := service.Incus.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
	if err != nil || !strings.EqualFold(instance.Status, "running") {
		return nil // Existing teardown guards own absent, stopped and unreachable guests.
	}
	values := execution.activeYard.Environment
	user, recorded := values[teardownOwnerUser]
	profiles, profilesRecorded := values[teardownOwnerProfiles]
	if !recorded && execution.snapshot() != nil {
		return nil // A resumed legacy plan did not approve an owner projection.
	}
	owner := service.InstalledOwner(ctx, loaded)
	if recorded && (user != owner.User || values[teardownOwnerUID] != strconv.Itoa(owner.UID) || profilesRecorded && profiles != owner.Profiles) {
		return fmt.Errorf("%w: installed teardown owner changed", domain.ErrPlanStale)
	}
	values[teardownOwnerUser], values[teardownOwnerUID] = owner.User, strconv.Itoa(owner.UID)
	// A resumed legacy snapshot did not approve a profile projection. Preserve
	// its original environment rather than adding new scope during recovery.
	if !recorded || profilesRecorded {
		values[teardownOwnerProfiles] = owner.Profiles
	}
	return nil
}

func applyTeardownOwner(values map[string]string, execution *teardownExecution) {
	if user, ok := execution.activeYard.Environment[teardownOwnerUser]; ok {
		values["DEV_USER"], values["DEV_UID"] = user, execution.activeYard.Environment[teardownOwnerUID]
		if profiles, known := execution.activeYard.Environment[teardownOwnerProfiles]; known {
			values["ENVIRONMENT_PROFILES"] = profiles
		}
	}
}

func (execution *teardownExecution) teardownOwnerBinding() domain.YardOwner {
	if execution.activeYard == nil {
		return domain.YardOwner{}
	}
	uid, _ := strconv.Atoi(execution.activeYard.Environment[teardownOwnerUID])
	return domain.YardOwner{User: execution.activeYard.Environment[teardownOwnerUser], UID: uid, Profiles: execution.activeYard.Environment[teardownOwnerProfiles]}
}
