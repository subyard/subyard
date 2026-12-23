package hosts

import (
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

// SourceRename renames the local owner whose settings come from a registered
// Git source. It is assessed before loading possibly broken effective settings:
// only the preserved explicit subtree contributes prospective settings.
type SourceRename struct {
	// Recovered is the owner identity that an interrupted rename to it
	// reached; nothing else is left to do.
	Recovered string
	Plan      configsync.HostIDRenamePlan
	// Loaded are the default settings for the operation's context.
	Loaded config.Loaded

	service   Service
	store     ownerinventory.Connections
	authority *RenameAuthority
}

// SourceRenameError is a failed phase of PrepareSourceRename: the recovery of
// an interrupted rename or the preparation of a new one. The caller names the
// phase, because an owner-local cause replaces any text wrapped around it.
type SourceRenameError struct {
	Recovery bool
	Cause    error
}

func (failure *SourceRenameError) Error() string { return failure.Cause.Error() }
func (failure *SourceRenameError) Unwrap() error { return failure.Cause }

// PrepareSourceRename finishes an interrupted rename to target or plans a new
// one. values is the source environment, home its configuration home. The
// caller closes a returned rename. An error is a SourceRenameError or already a
// complete message.
func (service Service) PrepareSourceRename(ctx context.Context, home string, values map[string]string, target, sourceID string) (rename *SourceRename, err error) {
	recovery, pendingRecovery, err := configsync.AssessHostIDRenameRecovery(home)
	if err != nil {
		return nil, &SourceRenameError{Recovery: true, Cause: err}
	}
	authority, err := service.ObserveRenameAuthority(ctx, home)
	if err != nil {
		return nil, &SourceRenameError{Cause: err}
	}
	defer func() {
		if err != nil {
			authority.Close()
		}
	}()
	if authority.installed {
		if selected := values["SUBYARD_CONFIG_DIR"]; selected != "" && filepath.Clean(selected) != authority.configDir {
			return nil, errors.New("host rename requires sealed configuration assets")
		}
		values["SUBYARD_CONFIG_DIR"] = authority.configDir
		if authority.admission.Metadata.Journal != nil && authority.admission.Metadata.Journal.Checkpoint != releasetransition.JournalComplete && sourceID == "" && !(pendingRecovery && recovery.Source) {
			return nil, errors.New("finish the pending release transition before renaming; explicit preserved-source recovery requires --source-host-id")
		}
	}
	store := ownerinventory.Connections{Root: filepath.Join(values["SUBYARD_HOME"], "owner-inventory")}
	if values["SUBYARD_HOME"] == "" {
		store.Root = filepath.Join(values["SUBYARD_OPERATOR_HOME"], ".subyard", "owner-inventory")
	}
	rename = &SourceRename{service: service, store: store, authority: authority}
	if err := GuardLocalRename(store, target); err != nil {
		return nil, &SourceRenameError{Cause: err}
	}
	if pendingRecovery {
		if recovery.Target != target {
			return nil, errors.New("host rename recovery targets a different identity; resume the original rename first")
		}
		if err := service.RecoverRename(ctx, recovery, store, authority); err != nil {
			return nil, &SourceRenameError{Recovery: true, Cause: err}
		}
		current, pending, err := configsync.ResolveHostID(home, nil)
		if err != nil || pending || current != target {
			return nil, errors.New("host rename recovery did not reach the requested owner identity")
		}
		rename.Recovered = current
		return rename, nil
	}
	if err := rename.plan(home, values, target, sourceID); err != nil {
		return nil, &SourceRenameError{Cause: err}
	}
	return rename, nil
}

// plan loads defaults only: that discovers typed file mappings without consuming
// damaged cache or local sources. Native preparation validates the complete
// prospective source plus local layers, including all yard ports and file overrides.
func (rename *SourceRename) plan(home string, values map[string]string, target, sourceID string) error {
	service := rename.service
	empty, err := os.MkdirTemp("/tmp", "subyard-rename-defaults-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(empty)
	defaults := map[string]string{}
	for key, value := range values {
		defaults[key] = value
	}
	defaults["SUBYARD_CONFIG_HOME"] = empty
	loaded, err := config.Load(config.LoadOptions{RepositoryRoot: service.RepositoryRoot, OperatorHome: values["SUBYARD_OPERATOR_HOME"], YardName: "default", Environment: defaults})
	if err != nil {
		return err
	}
	loaded.Context.Paths.ConfigHome = home
	loaded.Context.Paths.OperatorHome = values["SUBYARD_OPERATOR_HOME"]
	loaded.Context.AccessKind = domain.AccessLocal
	rename.Loaded = loaded
	rename.Plan, err = configsync.PrepareHostIDRenameWithSource(configsync.Options{ConfigHome: home, RepositoryRoot: service.RepositoryRoot, OperatorHome: values["SUBYARD_OPERATOR_HOME"], Environment: values, FileSettings: config.SyncableFileMappings(loaded)}, target, sourceID)
	return err
}

// Consequences describe the planned rename to the operator.
func (rename *SourceRename) Consequences() []string {
	return append([]string{fmt.Sprintf("rename owner HostID %s -> %s; preserve local overrides, ports and runtime resource identities", rename.Plan.OldHostID, rename.Plan.NewHostID)}, rename.Plan.SourceConsequences()...)
}

// Apply renames the owner while the authority observed for the plan holds.
func (rename *SourceRename) Apply(ctx context.Context) error {
	err := rename.authority.WithLock(ctx, func() error {
		return rename.store.WithAvailableLocalHostID(ctx, rename.Plan.NewHostID, func() error { return configsync.ApplyHostIDRename(rename.Plan) })
	})
	if errors.Is(err, configsync.ErrPlanStale) {
		return domain.ErrPlanStale
	}
	return err
}

func (rename *SourceRename) Close() { rename.authority.Close() }
