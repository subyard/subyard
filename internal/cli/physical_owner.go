package cli

import (
	"context"
	"maps"
	"strconv"
	"time"

	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// An unreadable applied identity keeps the desired context, as before this
// projection existed, so an unresponsive or damaged guest cannot block stop,
// teardown or a resource shutdown. The read is bounded for the same reason.
func (cli *CLI) physicalOwner(ctx context.Context, loaded config.Loaded) domain.YardOwner {
	bounded, cancel := context.WithTimeout(ctx, physicalOwnerTimeout)
	defer cancel()
	target, err := cli.appliedIntegrationTarget(bounded, settings.Target{Name: loaded.Context.YardName, Loaded: loaded})
	if err != nil {
		target.Loaded = loaded
	}
	return domain.YardOwner{User: target.Loaded.Context.DevUser, UID: target.Loaded.Context.DevUID, Profiles: target.Loaded.Environment["ENVIRONMENT_PROFILES"]}
}

const physicalOwnerTimeout = 30 * time.Second

// withInstalledAccount addresses the account that the yard has now.
func (cli *CLI) withInstalledAccount(ctx context.Context, loaded config.Loaded) config.Loaded {
	owner := cli.physicalOwner(ctx, loaded)
	if owner.User == loaded.Context.DevUser {
		return loaded
	}
	loaded.Environment = maps.Clone(loaded.Environment)
	loaded.Environment["DEV_USER"], loaded.Environment["DEV_UID"] = owner.User, strconv.Itoa(owner.UID)
	loaded.Context.DevUser, loaded.Context.DevUID = owner.User, owner.UID
	return loaded
}
