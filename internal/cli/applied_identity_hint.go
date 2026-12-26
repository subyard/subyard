package cli

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

func (service *setupService) PublishIdentityHint(ctx context.Context, loaded config.Loaded) error {
	if service.Supplied || loaded.Context.AccessKind != domain.AccessLocal {
		return nil
	}
	runtime := service.Open(loaded, nil).(setup.Platform)
	instance, err := runtime.Instances().Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
	if errors.Is(err, ports.ErrInstanceNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !strings.EqualFold(instance.Status, "running") {
		return nil
	}
	user, uid, err := runtime.VerifiedAppliedDeveloperIdentity(ctx)
	if err != nil {
		return err
	}
	source, uuid, err := runtime.DeveloperIdentityObservationBinding(ctx)
	if err != nil {
		return err
	}
	release, err := identityReleaseBinding(loaded.Context.Paths.ConfigHome)
	if err != nil {
		return err
	}
	_, before, err := config.ReadAppliedIdentityHint(loaded.Context.Paths.ConfigHome, loaded.Context.YardName)
	if err != nil {
		return err
	}
	hint := config.AppliedIdentityHint{Schema: 1, Yard: loaded.Context.YardName, UUID: uuid, Source: source, Release: release, User: user, UID: uid}
	return config.PublishAppliedIdentityHint(loaded.Context.Paths.ConfigHome, hint, before)
}

func identityReleaseBinding(root string) (string, error) {
	snapshot, err := config.ReadPersistentFileSnapshot(root, filepath.Join(root, "release-transition", "v2", "journal.json"))
	if err != nil {
		return "", err
	}
	return appoperation.StateDigest(config.BindPersistentSnapshot(snapshot)), nil
}
