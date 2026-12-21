package hosts

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

func GuardLocalRename(store ownerinventory.Connections, hostID string) error {
	connections, err := store.ListReadOnly()
	if err != nil {
		return err
	}
	for _, connection := range connections {
		if connection.HostID == hostID {
			return fmt.Errorf("owner HostID %q is already registered for a remote owner", hostID)
		}
	}
	return nil
}

func (service Service) RecoverLocalRename(ctx context.Context, loaded config.Loaded) error {
	recovery, pending, err := configsync.AssessHostIDRenameRecovery(loaded.Context.Paths.ConfigHome)
	if err != nil || !pending {
		return err
	}
	store := ownerinventory.Connections{Root: filepath.Join(loaded.Context.Paths.DataHome, "owner-inventory")}
	return service.RecoverRename(ctx, recovery, store, nil)
}

func (service Service) RecoverRename(ctx context.Context, recovery configsync.HostIDRenameRecoveryPlan, store ownerinventory.Connections, authority *RenameAuthority) error {
	recover := func() error {
		return store.WithAvailableLocalHostID(ctx, recovery.Target, func() error { return configsync.RecoverHostIDRenameExact(recovery) })
	}
	if authority != nil {
		return authority.WithLock(ctx, recover)
	}
	if !recovery.Source {
		return recover()
	}
	authority, err := service.ObserveRenameAuthority(ctx, recovery.ConfigHome)
	if err != nil {
		return err
	}
	defer authority.Close()
	return authority.WithLock(ctx, recover)
}

// The same protected authority encloses first publication and durable recovery.
// Observing a journal never substitutes for holding migrations/update.lock.
type RenameAuthority struct {
	service            Service
	runtime            SourceInspector
	store              *releasetransition.POSIXV2Store
	home               string
	installed          bool
	configDir, tooling string
	admission          releasetransition.SourceAdmission
	owner              OwnerWrite
}

func (authority *RenameAuthority) Close() { _ = authority.runtime.Close() }

func (service Service) ObserveRenameAuthority(ctx context.Context, home string) (authority *RenameAuthority, err error) {
	runtime := service.OpenInspector()
	authority = &RenameAuthority{service: service, runtime: runtime, home: home}
	defer func() {
		if err != nil {
			authority.Close()
		}
	}()
	values := service.SourceEnvironment()
	authority.owner, err = service.CaptureOwner(config.Loaded{Context: domain.Context{Paths: domain.RuntimePaths{
		DataHome: cmp.Or(values["SUBYARD_HOME"], filepath.Join(values["SUBYARD_OPERATOR_HOME"], ".subyard")), ConfigHome: home,
	}}})
	if err != nil {
		return authority, err
	}
	authority.store, err = releasetransition.NewPOSIXV2Store(home)
	if err != nil {
		return authority, err
	}
	runtimeRoot, releaseHome, installed, err := service.Installation()
	if err != nil {
		return authority, err
	}
	if installed && releaseHome != home {
		return authority, errors.New("owner rename release context changed")
	}
	if installed {
		if _, rootErr := os.Lstat(runtimeRoot); errors.Is(rootErr, os.ErrNotExist) {
			snapshot, readErr := authority.store.ReadCurrentJournal()
			if readErr == nil && !snapshot.Exists {
				installed = false
			}
		}
	}
	authority.installed = installed
	if installed {
		authority.configDir, authority.tooling, err = runtime.InspectSourceTooling(ctx, runtimeRoot, service.RepositoryRoot)
		if err != nil {
			return authority, err
		}
		authority.admission, err = service.InspectAdmission(ctx, runtime)
		return authority, err
	}
	refused, err := service.GateRefuses(ctx)
	if err != nil {
		return authority, err
	}
	if refused {
		return authority, errors.New("protected release history does not admit owner source repair")
	}
	return authority, nil
}

func (authority *RenameAuthority) WithLock(ctx context.Context, apply func() error) error {
	release, err := authority.owner(ctx)
	if err != nil {
		return err
	}
	defer release()
	unlock, err := authority.store.Lock()
	if err != nil {
		return err
	}
	defer unlock()
	current, err := authority.service.ObserveRenameAuthority(ctx, authority.home)
	if err != nil {
		return err
	}
	defer current.Close()
	if current.installed != authority.installed || current.configDir != authority.configDir || current.tooling != authority.tooling || current.admission.Binding != authority.admission.Binding {
		return fmt.Errorf("%w: owner rename protected authority changed", domain.ErrPlanStale)
	}
	return apply()
}
