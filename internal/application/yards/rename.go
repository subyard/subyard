package yards

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ownerservice"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardrename"
)

// Markers is the Incus capability a rename of an owner-local yard
// requires. InspectYardMarkers checks, before the commit point, every
// condition RenameYardMarkers enforces after it, so a committed rename
// converges.
type Markers interface {
	InspectYardMarkers(ctx context.Context, project, instance, old, renamed string) (found, unregistered bool, err error)
	RenameYardMarkers(ctx context.Context, project, instance, old, renamed string) error
}

// PendingPersistReader lists the persist transfers whose guest descriptor
// names the yard; the rename waits until init finishes them.
type PendingPersistReader interface {
	PendingPersistTransfers(context.Context) ([]string, error)
}

// ProfileServices applies a profile's owner service, or removes it with the
// artifacts it owns.
type ProfileServices interface {
	ApplyProfileService(context.Context, string, []ports.TeardownArtifact) error
}

// Renames renames owner-local yards of one installation.
type Renames struct {
	RepositoryRoot                     string
	ConfigHome, DataHome, OperatorHome string
	// LoadYard loads a yard under either of its names.
	LoadYard func(name string) (config.Loaded, error)
	Incus    func() ports.IncusReader
	// CommandName reports whether a core or a profile command has this name.
	CommandName     func(name string) (core, resource bool)
	ProfileServices func(config.Loaded) ProfileServices
	ArtifactBinding func(path string) (string, error)
	// Network is the host network policy of a yard, or nil without one; it
	// holds the host network lock only for its write.
	Network     func(domain.Context) *yardnetwork.Service
	Credentials func(config.Loaded) (Credentials, error)
	// PersistTransfers reads the pending transfers of a running yard, if its
	// runtime can.
	PersistTransfers func(config.Loaded) (PendingPersistReader, bool)
	// LockAgent ends the SSH-agent grant of a yard name.
	LockAgent    func(ctx context.Context, yard string) error
	HardCleanups func() ([]string, error)
	AdmitWrite   func(context.Context, config.Loaded) (func(), error)
	Warn         func(message string)
	// Interrupt, when set, cuts the rename at a named step.
	Interrupt func(string) error
}

// Engine wires the native effects. The SSH-agent grant is the old
// name's: a later unlock creates the grant of the new name.
func (renames Renames) Engine(old string) yardrename.Engine {
	incusPort := renames.Incus()
	engine := yardrename.Engine{
		Warn: renames.Warn,
		LockAgent: func(ctx context.Context) error {
			return renames.LockAgent(ctx, old)
		},
		RemoveProfiles: func(ctx context.Context, yard string, names []string) error {
			loaded, err := renames.LoadYard(yard)
			if err != nil {
				return err
			}
			definitions, err := profile.Load(renames.RepositoryRoot)
			if err != nil {
				return err
			}
			runtime := renames.ProfileServices(loaded)
			for _, definition := range definitions {
				if !slices.Contains(names, definition.Name) {
					continue
				}
				artifacts := []ports.TeardownArtifact{}
				for _, path := range managedPaths(loaded, definition) {
					binding, err := renames.ArtifactBinding(path)
					if err != nil {
						return err
					}
					artifacts = append(artifacts, ports.TeardownArtifact{Path: path, Binding: binding})
				}
				if err := runtime.ApplyProfileService(ctx, definition.Name, artifacts); err != nil {
					return err
				}
			}
			return nil
		},
		ApplyProfiles: func(ctx context.Context, yard string, names []string) error {
			loaded, err := renames.LoadYard(yard)
			if err != nil {
				return err
			}
			runtime := renames.ProfileServices(loaded)
			for _, name := range names {
				if err := runtime.ApplyProfileService(ctx, name, nil); err != nil {
					return err
				}
			}
			return nil
		},
		Stores:    renames.Stores(),
		Interrupt: renames.Interrupt,
	}
	// Without the capability the engine refuses a plan that relabels markers.
	if markers, ok := incusPort.(Markers); ok {
		engine.Markers = markers.RenameYardMarkers
	}
	return engine
}

// Stores are the stores that name yards. A rename keys each by the
// yard's stable ID before its commit point, while only the old name is
// registered.
func (renames Renames) Stores() []yardrename.IDKeyedStore {
	return []yardrename.IDKeyedStore{renames.networkStore(), yardrename.EndpointStore(renames.DataHome), renames.credentialStore()}
}

// networkStore is the host network policy and the yard's network
// ACL label of an owner-local yard.
func (renames Renames) networkStore() yardrename.IDKeyedStore {
	service := func(yard yardrename.YardRef) (*yardnetwork.Service, config.Loaded, error) {
		loaded, err := renames.LoadYard(yard.Name)
		if err != nil || loaded.Context.AccessKind != domain.AccessLocal || yard.Name == "default" {
			return nil, loaded, err
		}
		service := renames.Network(loaded.Context)
		if service == nil {
			return nil, loaded, errors.New("the host network policy is unavailable")
		}
		return service, loaded, nil
	}
	return yardrename.IDKeyedStore{
		Name: "network policy",
		Readiness: func(ctx context.Context, yard yardrename.YardRef) (yardrename.StoreReadiness, error) {
			service, loaded, err := service(yard)
			if err != nil || service == nil {
				return yardrename.StoreReadiness{}, err
			}
			network, err := service.RenameReadiness(ctx, yardnetwork.ContextYard(loaded.Context))
			return yardrename.StoreReadiness{Keyed: network.Keyed, Refusals: network.Refusals,
				Consequence: fmt.Sprintf("key the network links, isolation binding and network ACL label of %s by its stable ID; the enforced rules stay", yard.Name)}, err
		},
		KeyByID: func(ctx context.Context, yard yardrename.YardRef) error {
			service, loaded, err := service(yard)
			if err != nil || service == nil {
				return err
			}
			return service.KeyYardByID(ctx, yardnetwork.ContextYard(loaded.Context))
		},
	}
}

// credentialStore is this host's exclusive credential assignments.
func (renames Renames) credentialStore() yardrename.IDKeyedStore {
	runtime := func(yard yardrename.YardRef) (Credentials, error) {
		loaded, err := renames.LoadYard(yard.Name)
		if err != nil {
			return nil, err
		}
		return renames.Credentials(loaded)
	}
	return yardrename.IDKeyedStore{
		Name: "exclusive credentials",
		Readiness: func(ctx context.Context, yard yardrename.YardRef) (yardrename.StoreReadiness, error) {
			runtime, err := runtime(yard)
			if err != nil {
				return yardrename.StoreReadiness{}, err
			}
			assigned, err := runtime.AssignedToYard(ctx, yard.Name)
			if err != nil {
				return yardrename.StoreReadiness{}, err
			}
			var readiness yardrename.StoreReadiness
			var keyed []string
			for _, assignment := range assigned {
				if assignment.Refusal != "" {
					readiness.Refusals = append(readiness.Refusals, fmt.Errorf("exclusive credential %s %s", assignment.CredentialID, assignment.Refusal))
				} else {
					keyed = append(keyed, assignment.CredentialID)
				}
			}
			if len(keyed) != 0 {
				readiness.Keyed = true
				readiness.Consequence = fmt.Sprintf("assign exclusive credentials %s to yard %s by its stable ID with their next assignment epoch; peers follow on their next sync",
					strings.Join(keyed, ", "), yard.Name)
			}
			return readiness, nil
		},
		KeyByID: func(ctx context.Context, yard yardrename.YardRef) error {
			runtime, err := runtime(yard)
			if err != nil {
				return err
			}
			return runtime.KeyYardByID(ctx, yard.Name, yard.ID)
		},
	}
}

// Facts observes everything a rename plan binds. A plan prepared
// again from fresh facts after confirmation must have the same state digest.
func (renames Renames) Facts(ctx context.Context, yard, target string) (yardrename.Facts, config.Loaded, error) {
	loaded, err := renames.LoadYard(yard)
	if err != nil {
		return yardrename.Facts{}, loaded, err
	}
	facts := yardrename.Facts{ConfigHome: renames.ConfigHome, DataHome: renames.DataHome, OperatorHome: renames.OperatorHome, Old: yard, New: target,
		Environment: loaded.Environment, Project: loaded.Context.IncusProject, Instance: loaded.Context.YardInstanceName}
	renames.observeOwners(ctx, loaded, target, &facts)
	if loaded.Context.AccessKind == domain.AccessLocal && yard != "default" {
		incusPort := renames.Incus()
		if markers, ok := incusPort.(Markers); !ok {
			facts.Refusals = append(facts.Refusals, errors.New("yard rename requires the Incus yard marker runtime"))
		} else {
			// The project markers move even when the instance is absent.
			found, unregistered, err := markers.InspectYardMarkers(ctx, facts.Project, facts.Instance, yard, target)
			facts.InstanceFound, facts.Unregistered = found, unregistered
			if err != nil {
				facts.Refusals = append(facts.Refusals, err)
			}
		}
		facts.Refusals = append(facts.Refusals, renames.persistRefusals(ctx, loaded, incusPort)...)
	}
	return facts, loaded, nil
}

// observeOwners records the facts only the command can observe:
// profile services and credentials that follow the rename, and refusals. Each
// check is independent; a failed read is its own refusal.
func (renames Renames) observeOwners(ctx context.Context, loaded config.Loaded, target string, facts *yardrename.Facts) {
	var refusals []error
	defer func() { facts.Refusals = append(facts.Refusals, refusals...) }()
	home, data, yard := renames.ConfigHome, renames.DataHome, loaded.Context.YardName
	if core, resource := renames.CommandName(target); core {
		refusals = append(refusals, fmt.Errorf("yard name %s is a yard command name", target))
	} else if resource {
		refusals = append(refusals, fmt.Errorf("yard name %s is a profile command name", target))
	}
	definitions, err := profile.Load(renames.RepositoryRoot)
	if err != nil {
		refusals = append(refusals, err)
	}
	for _, definition := range definitions {
		if definition.InfrastructureService != nil {
			records, err := (ownerservice.Registry{Root: filepath.Join(data, "services")}).List(definition.InfrastructureService.ID)
			if err != nil {
				refusals = append(refusals, err)
			}
			for _, record := range records {
				if record.Yard == yard {
					refusals = append(refusals, fmt.Errorf("yard %s runs infrastructure service %s; service yards cannot be renamed", yard, record.Service))
				}
			}
		}
		for _, path := range managedPaths(loaded, definition) {
			if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				refusals = append(refusals, err)
				continue
			}
			if definition.OwnerService == "" {
				// Per-yard state without an owner service has no contract that
				// recreates it under the new name.
				refusals = append(refusals, fmt.Errorf("profile %s keeps yard state at %s without an owner service; renaming it is not supported", definition.Name, path))
			} else if !slices.Contains(facts.Profiles, definition.Name) {
				facts.Profiles = append(facts.Profiles, definition.Name)
			}
		}
	}
	// Prepare refuses an identity record it cannot read.
	id, _, _ := config.ReadYardIdentity(home, yard)
	keyed, storeRefusals := yardrename.ObserveStores(ctx, renames.Stores(), yardrename.YardRef{Name: yard, ID: id})
	facts.Keyed = keyed
	refusals = append(refusals, storeRefusals...)
	store, err := releasetransition.NewPOSIXV2Store(home)
	if err == nil {
		snapshot, readErr := store.ReadCurrentJournal()
		err = readErr
		if readErr == nil && snapshot.Exists {
			journal, parseErr := releasetransition.ParseJournal(snapshot.Payload)
			err = parseErr
			if parseErr == nil && journal.Checkpoint != releasetransition.JournalComplete {
				refusals = append(refusals, errors.New("finish the pending release transition with yard migrate before renaming a yard"))
			}
		}
	}
	if err != nil {
		refusals = append(refusals, err)
	}
	if _, renaming, err := configsync.AssessHostIDRenameRecovery(home); err != nil {
		refusals = append(refusals, err)
	} else if renaming {
		refusals = append(refusals, errors.New("finish the pending owner HostID rename first"))
	}
	if _, err := os.Lstat(configsync.TransactionPath(home)); err == nil {
		refusals = append(refusals, errors.New("finish the pending configuration sync first"))
	} else if !errors.Is(err, os.ErrNotExist) {
		refusals = append(refusals, err)
	}
	if journals, err := renames.HardCleanups(); err != nil {
		refusals = append(refusals, err)
	} else if len(journals) != 0 {
		refusals = append(refusals, errors.New("finish the pending yard cleanup --hard first"))
	}
	if journals, err := (ownerinventory.Connections{Root: filepath.Join(data, "owner-inventory")}).InspectPendingRecovery(); err != nil {
		refusals = append(refusals, err)
	} else if len(journals) != 0 {
		refusals = append(refusals, fmt.Errorf("finish the pending owner inventory operation first (%s)", strings.Join(journals, ", ")))
	}
}

// persistRefusals refuses a rename of a running yard while a persist
// transfer recorded under its current name is pending in the guest.
func (renames Renames) persistRefusals(ctx context.Context, loaded config.Loaded, incusPort ports.Incus) []error {
	instance, err := incusPort.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
	if errors.Is(err, ports.ErrInstanceNotFound) || err == nil && !strings.EqualFold(instance.Status, "running") {
		return nil
	}
	if err != nil {
		return []error{fmt.Errorf("read instance %s/%s: %w", loaded.Context.IncusProject, loaded.Context.YardInstanceName, err)}
	}
	reader, ok := renames.PersistTransfers(loaded)
	if !ok {
		return []error{errors.New("yard rename requires the persist transfer runtime of a running yard")}
	}
	pending, err := reader.PendingPersistTransfers(ctx)
	if err != nil {
		return []error{fmt.Errorf("read persist transfers: %w", err)}
	}
	var refusals []error
	for _, transfer := range pending {
		refusals = append(refusals, fmt.Errorf("persist transfer %s is pending under the current yard name; run yard -Y %s init to finish it first", transfer, loaded.Context.YardName))
	}
	return refusals
}

// managedPaths are a profile's per-yard state paths of the loaded yard.
func managedPaths(loaded config.Loaded, definition profile.Definition) []string {
	var paths []string
	for _, managed := range definition.ManagedPaths {
		if !strings.Contains(managed.Path, "{yard}") {
			continue
		}
		root := loaded.Context.Paths.DataHome
		if managed.Root == "operator" {
			root = loaded.Context.Paths.OperatorHome
		}
		paths = append(paths, filepath.Join(root, strings.ReplaceAll(managed.Path, "{yard}", loaded.Context.YardName)))
	}
	return paths
}

// Lock takes the owner mutation barrier and the release
// transition store lock that every rename apply and recovery holds.
func (renames Renames) Lock(ctx context.Context, loaded config.Loaded) (func(), error) {
	release, err := renames.AdmitWrite(ctx, loaded)
	if err != nil {
		return nil, err
	}
	store, err := releasetransition.NewPOSIXV2Store(loaded.Context.Paths.ConfigHome)
	if err != nil {
		release()
		return nil, err
	}
	unlock, err := store.Lock()
	if err != nil {
		release()
		return nil, err
	}
	return func() { unlock(); release() }, nil
}

// Recheck refuses a rename whose facts changed since the operator confirmed
// the plan with this state digest. Its caller holds the owner and release locks.
func (renames Renames) Recheck(ctx context.Context, yard, target, confirmed string) error {
	fresh, _, err := renames.Facts(ctx, yard, target)
	if err != nil {
		return err
	}
	again, err := yardrename.Prepare(fresh)
	if err != nil {
		return err
	}
	if again.StateDigest() != confirmed {
		return fmt.Errorf("%w: yard %s changed after confirmation; review the new plan", domain.ErrPlanStale, yard)
	}
	return nil
}

// InspectRename reports a pending rename journal in yard check.
func InspectRename(home string) []domain.Inspected {
	plan, pending, err := yardrename.Pending(home)
	result := domain.InspectionRead("journals.yard-rename.read", "config", err)
	if pending {
		result = append(result, domain.Inspected{Key: "journals.yard-rename", State: domain.InspectedBlocked, Resource: yardrename.JournalPath(home),
			Message: fmt.Sprintf("yard rename %s -> %s is pending", plan.Old, plan.New), Next: fmt.Sprintf("yard -Y %s rename %s", plan.Old, plan.New)})
	}
	return result
}
