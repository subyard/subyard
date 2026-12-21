package hosts

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
)

// Operation retains the native transaction plan. Controller registrations
// always stay on this controller, including when the selected yard is remote.
type Operation struct {
	service      Service
	loaded       config.Loaded
	Action       domain.ActionID
	store        ownerinventory.Connections
	registration *ownerinventory.RegistrationPlan
	repair       *ownerinventory.RepairPlan
	removal      *ownerinventory.RemovalPlan
	rename       *configsync.HostIDRenamePlan
	authority    *RenameAuthority
	client       ownerinventory.Client
	connection   ownerinventory.Connection
	snapshot     ownerinventory.Snapshot
	Consequences []string
	Step         domain.OperationStep
	Result       string
}

func (operation *Operation) StateDigest() string {
	switch {
	case operation.registration != nil:
		return operation.registration.StateDigest()
	case operation.repair != nil:
		return operation.repair.StateDigest()
	case operation.removal != nil:
		return operation.removal.StateDigest()
	default:
		if operation.authority != nil {
			return appoperation.StateDigest(struct{ Rename, Tooling, Admission string }{operation.rename.StateDigest(), operation.authority.tooling, operation.authority.admission.Binding})
		}
		return operation.rename.StateDigest()
	}
}

func (service Service) snapshot(inventory domain.OwnerInventory) ownerinventory.Snapshot {
	fetchedAt := time.Now().UTC()
	if service.Clock != nil {
		fetchedAt = service.Clock.Now().UTC()
	}
	return ownerinventory.Snapshot{FetchedAt: fetchedAt, Inventory: inventory}
}

func (service Service) Prepare(ctx context.Context, loaded config.Loaded, verb, target, sourceHostID string) (*Operation, error) {
	operation := &Operation{service: service, loaded: loaded, Action: domain.ActionID("host." + verb),
		store: ownerinventory.Connections{Root: filepath.Join(loaded.Context.Paths.DataHome, "owner-inventory")}}
	operation.Step = domain.OperationStep{ID: "host." + verb, Decision: domain.StepApply}
	if verb == "rename" {
		if err := GuardLocalRename(operation.store, target); err != nil {
			return nil, err
		}
		plan, err := configsync.PrepareHostIDRenameWithSource(configsync.Options{ConfigHome: loaded.Context.Paths.ConfigHome, RepositoryRoot: service.RepositoryRoot, OperatorHome: loaded.Context.Paths.OperatorHome, Environment: service.BaseEnvironment, FileSettings: config.SyncableFileMappings(loaded)}, target, sourceHostID)
		if err != nil {
			return nil, fmt.Errorf("prepare owner HostID rename: %w", err)
		}
		if _, registered, err := configsync.ReadSourceRecord(plan.ConfigHome); err != nil {
			return nil, err
		} else if registered {
			operation.authority, err = service.ObserveRenameAuthority(ctx, plan.ConfigHome)
			if err != nil {
				return nil, err
			}
		}
		operation.rename = &plan
		operation.Consequences = []string{
			fmt.Sprintf("rename owner HostID %s -> %s", plan.OldHostID, plan.NewHostID),
			"replace the persisted owner HostID",
			"migrate machine-local configuration references atomically",
			"leave yard, Incus, storage and SSH runtime resource names unchanged",
		}
		operation.Consequences = append(operation.Consequences, plan.SourceConsequences()...)
		operation.Step.Target = "owner identity " + plan.OldHostID
		operation.Step.Observed, operation.Step.Desired = plan.OldHostID, plan.NewHostID
		operation.Step.Preconditions = []string{"owner identity and configuration manifest match the captured baseline"}
		operation.Step.Verify = "read the persisted owner HostID"
		operation.Result = fmt.Sprintf("Owner HostID renamed: %s -> %s", plan.OldHostID, plan.NewHostID)
		return operation, nil
	}
	endpoint := target
	if verb != "add" {
		connections, err := operation.store.List()
		if err != nil {
			return nil, fmt.Errorf("read owner-host registrations: %w", err)
		}
		found := false
		for _, candidate := range connections {
			if candidate.HostID == target {
				operation.connection, found = candidate, true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("OwnerHost %q is not registered", target)
		}
		endpoint = operation.connection.Destination
	}
	if verb == "remove" {
		if err := service.guardLegacyRoutes(ctx, loaded, operation.connection); err != nil {
			return nil, err
		}
		client, err := operation.store.TrustedSSHClient(operation.connection, service.SSH())
		if err != nil {
			return nil, fmt.Errorf("prepare OwnerHost %q removal refresh: %w", target, err)
		}
		operation.client = client
		callContext, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		fetched, err := client.FetchForConnection(callContext, operation.connection)
		if err != nil {
			return nil, fmt.Errorf("refresh OwnerHost %q before removal: %w", target, err)
		}
		if fetched.Rename != nil {
			return nil, fmt.Errorf("OwnerHost identity changed %q -> %q during removal preflight; repair the registration before removal", target, fetched.Inventory.HostID)
		}
		operation.snapshot = service.snapshot(fetched.Inventory)
		plan, err := operation.store.PrepareRemoval(operation.connection, operation.snapshot)
		if err != nil {
			return nil, fmt.Errorf("prepare OwnerHost %q removal: %w", target, err)
		}
		operation.removal = &plan
		operation.Consequences = []string{
			"remove controller registration for OwnerHost " + target,
			"remove controller-owned connection, trust routes and cached inventory",
			"leave the owner host, yards, instances and projects unchanged",
			"refuse removal while authoritative owner inventory contains project references",
		}
		operation.Step.Target = "controller registration " + target
		operation.Step.Observed, operation.Step.Desired = "registered", "absent"
		operation.Step.Preconditions = []string{"registered connection matches the captured baseline", "no legacy routes or controller project references", "fresh trusted owner inventory has no project references after acquiring the host mutation lock"}
		operation.Step.Verify = "read registrations and confirm this HostID is absent"
		operation.Result = "OwnerHost registration removed: " + target
		return operation, nil
	}
	if !domain.SafeSSHTarget(endpoint) {
		return nil, fmt.Errorf("%w: invalid owner endpoint %q", ErrUsage, endpoint)
	}
	trust, err := service.SSH().AssessHostKey(ctx, operation.store.Root, endpoint)
	if err != nil {
		return nil, fmt.Errorf("assess OwnerHost SSH key: %w", err)
	}
	client, err := ownerinventory.CandidateSSHClient(operation.store.Root, endpoint, trust, service.SSH())
	if err != nil {
		return nil, fmt.Errorf("prepare OwnerHost candidate transport: %w", err)
	}
	callContext, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	inventory, err := client.Fetch(callContext, "")
	if err != nil {
		return nil, fmt.Errorf("read authoritative owner inventory: %w", err)
	}
	// Registration and repair store the recorded projection; their plans and
	// verification bind exactly that.
	operation.snapshot = service.snapshot(inventory).Recorded()
	operation.Step.Verify = "read the registered connection and cached authoritative inventory"
	if verb == "add" {
		plan, err := operation.store.PrepareRegistration(ownerinventory.Connection{
			HostID: inventory.HostID, Destination: endpoint, Trust: &trust,
		}, operation.snapshot)
		if err != nil {
			return nil, fmt.Errorf("prepare OwnerHost registration: %w", err)
		}
		operation.registration = &plan
		yardNames := make([]string, 0, len(inventory.Yards))
		for _, yard := range inventory.Yards {
			yardNames = append(yardNames, yard.Name)
		}
		sort.Strings(yardNames)
		operation.Consequences = []string{
			fmt.Sprintf("register OwnerHost %s at %s (SSH %s)", inventory.HostID, endpoint, trust.Fingerprint),
			"store one controller connection keyed by the authoritative HostID",
			"pin SSH server key " + trust.Fingerprint + " for strict owner refresh",
			fmt.Sprintf("discover authoritative yards [%s] without controller yard aliases", strings.Join(yardNames, ", ")),
			"cache owner inventory; leave the owner host and all runtime resources unchanged",
		}
		operation.Step.Target = "controller registration " + plan.HostID
		operation.Step.Observed = "no managed registration"
		operation.Step.Desired = fmt.Sprintf("HostID %s at %s with SSH %s and %d authoritative yards", plan.HostID, endpoint, trust.Fingerprint, len(inventory.Yards))
		operation.Step.Preconditions = []string{"captured registration baseline has no conflicting HostID, endpoint, cache or routing state"}
		operation.Result = fmt.Sprintf("OwnerHost registered: %s (%d yards)", inventory.HostID, len(inventory.Yards))
		return operation, nil
	}
	plan, err := operation.store.PrepareRepair(target, trust, operation.snapshot)
	if err != nil {
		return nil, fmt.Errorf("prepare OwnerHost %q repair: %w", target, err)
	}
	operation.repair = &plan
	operation.Consequences = []string{
		fmt.Sprintf("repair OwnerHost %s -> %s (SSH %s -> %s)", plan.OldHostID, plan.NewHostID, plan.OldFingerprint, plan.NewFingerprint),
		"replace SSH server fingerprint " + plan.OldFingerprint + " -> " + plan.NewFingerprint,
		"migrate connection, cache, project routing and transport metadata atomically",
		"leave the owner host, yards, instances and projects unchanged",
	}
	operation.Step.Target = "controller registration " + target
	operation.Step.Observed = fmt.Sprintf("HostID %s with SSH %s", plan.OldHostID, plan.OldFingerprint)
	operation.Step.Desired = fmt.Sprintf("HostID %s with SSH %s", plan.NewHostID, plan.NewFingerprint)
	operation.Step.Preconditions = []string{"captured controller connection is unchanged", "new HostID has no conflicting registration, cache or routing state"}
	operation.Result = fmt.Sprintf("OwnerHost repaired: %s -> %s (%s)", plan.OldHostID, plan.NewHostID, plan.NewFingerprint)
	return operation, nil
}

func (service Service) guardLegacyRoutes(ctx context.Context, loaded config.Loaded, connection ownerinventory.Connection) error {
	records, err := service.Remotes(loaded).List(ctx)
	if err != nil {
		return fmt.Errorf("list OwnerHost %q legacy routes: %w", connection.HostID, err)
	}
	for _, record := range records {
		if record.Spec.OwnerEndpoint == connection.Destination {
			alias := record.Spec.LegacyAlias
			return fmt.Errorf("OwnerHost %q still has legacy route %q; remove it with `yard remote remove %s` before host removal", connection.HostID, alias, alias)
		}
	}
	return nil
}

func (operation *Operation) Apply(ctx context.Context) error {
	service, loaded := operation.service, operation.loaded
	release, err := service.AdmitWrite(ctx, loaded)
	if err != nil {
		return err
	}
	defer release()
	switch {
	case operation.registration != nil:
		if err := operation.store.ApplyRegistration(*operation.registration); err != nil {
			return err
		}
	case operation.repair != nil:
		if err := operation.store.ApplyRepair(*operation.repair); err != nil {
			return err
		}
	case operation.removal != nil:
		// Legacy routes are a separate store; validate their guard again after consent.
		if err := service.guardLegacyRoutes(ctx, loaded, operation.connection); err != nil {
			return err
		}
		_, err := operation.store.ApplyRemoval(ctx, *operation.removal, func(ctx context.Context, current ownerinventory.Connection) (ownerinventory.Snapshot, error) {
			fetched, err := operation.client.FetchForConnection(ctx, current)
			if err != nil {
				return ownerinventory.Snapshot{}, err
			}
			if fetched.Rename != nil {
				return ownerinventory.Snapshot{}, errors.New("owner identity changed after confirmation; repair and re-run host removal")
			}
			return service.snapshot(fetched.Inventory), nil
		})
		if err != nil {
			return err
		}
	default:
		apply := func() error {
			return operation.store.WithAvailableLocalHostID(ctx, operation.rename.NewHostID, func() error { return configsync.ApplyHostIDRename(*operation.rename) })
		}
		var err error
		if operation.authority != nil {
			err = operation.authority.WithLock(ctx, apply)
		} else {
			err = apply()
		}
		if err != nil {
			if errors.Is(err, configsync.ErrPlanStale) {
				return fmt.Errorf("%w: %w", domain.ErrPlanStale, err)
			}
			return err
		}
		current, pending, err := configsync.ResolveHostID(operation.rename.ConfigHome, nil)
		if err != nil {
			return err
		}
		if pending || current != operation.rename.NewHostID {
			return errors.New("owner HostID rename verification failed")
		}
		return nil
	}
	return operation.verify()
}

func (operation *Operation) verify() error {
	connections, err := operation.store.List()
	if err != nil {
		return err
	}
	hostID, fingerprint := "", ""
	switch {
	case operation.registration != nil:
		hostID, fingerprint = operation.registration.HostID, operation.registration.Fingerprint
	case operation.repair != nil:
		hostID, fingerprint = operation.repair.NewHostID, operation.repair.NewFingerprint
	default:
		for _, connection := range connections {
			if connection.HostID == operation.removal.HostID {
				return errors.New("owner registration removal verification failed")
			}
		}
		return nil
	}
	for _, connection := range connections {
		if connection.HostID == hostID && connection.Trust != nil && connection.Trust.Fingerprint == fingerprint {
			snapshot, err := (ownerinventory.Cache{Root: operation.store.Root}).Read(hostID)
			if err != nil {
				return err
			}
			if appoperation.StateDigest(snapshot) != appoperation.StateDigest(operation.snapshot) {
				return errors.New("owner registration inventory verification failed")
			}
			return nil
		}
	}
	return errors.New("owner registration connection verification failed")
}

// Close releases the release metadata that a protected rename observed.
func (operation *Operation) Close() error {
	if operation.authority != nil {
		operation.authority.Close()
	}
	return nil
}
