package teardown

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

const ownerUser = "SUBYARD_TEARDOWN_DEV_USER"
const ownerUID = "SUBYARD_TEARDOWN_DEV_UID"
const ownerProfiles = "SUBYARD_TEARDOWN_ENVIRONMENT_PROFILES"

func (service *Service) bindOwner(ctx context.Context, loaded config.Loaded, execution *Execution) error {
	instance, err := service.Incus.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
	if err != nil || !strings.EqualFold(instance.Status, "running") {
		return nil // Existing teardown guards own absent, stopped and unreachable guests.
	}
	values := execution.activeYard.Environment
	user, recorded := values[ownerUser]
	profiles, profilesRecorded := values[ownerProfiles]
	if !recorded && execution.Snapshot() != nil {
		return nil // A resumed legacy plan did not approve an owner projection.
	}
	owner := service.InstalledOwner(ctx, loaded)
	if recorded && (user != owner.User || values[ownerUID] != strconv.Itoa(owner.UID) || profilesRecorded && profiles != owner.Profiles) {
		return fmt.Errorf("%w: installed teardown owner changed", domain.ErrPlanStale)
	}
	values[ownerUser], values[ownerUID] = owner.User, strconv.Itoa(owner.UID)
	// A resumed legacy snapshot did not approve a profile projection. Preserve
	// its original environment rather than adding new scope during recovery.
	if !recorded || profilesRecorded {
		values[ownerProfiles] = owner.Profiles
	}
	return nil
}

func applyOwner(values map[string]string, execution *Execution) {
	if user, ok := execution.activeYard.Environment[ownerUser]; ok {
		values["DEV_USER"], values["DEV_UID"] = user, execution.activeYard.Environment[ownerUID]
		if profiles, known := execution.activeYard.Environment[ownerProfiles]; known {
			values["ENVIRONMENT_PROFILES"] = profiles
		}
	}
}

func (execution *Execution) ownerBinding() domain.YardOwner {
	if execution.activeYard == nil {
		return domain.YardOwner{}
	}
	uid, _ := strconv.Atoi(execution.activeYard.Environment[ownerUID])
	return domain.YardOwner{User: execution.activeYard.Environment[ownerUser], UID: uid, Profiles: execution.activeYard.Environment[ownerProfiles]}
}
