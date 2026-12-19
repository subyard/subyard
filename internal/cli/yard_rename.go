package cli

import (
	"context"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/command"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/credentialruntime"
	"github.com/Subyard/Subyard/internal/adapters/networkruntime"
	"github.com/Subyard/Subyard/internal/adapters/sshagentruntime"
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

// yardMarkers is the Incus capability a rename of an owner-local yard
// requires. InspectYardMarkers checks, before the commit point, every
// condition RenameYardMarkers enforces after it, so a committed rename
// converges.
type yardMarkers interface {
	InspectYardMarkers(ctx context.Context, project, instance, old, renamed string) (bool, error)
	RenameYardMarkers(ctx context.Context, project, instance, old, renamed string) error
}

type yardRenameInvocation struct {
	target string
	check  bool
	yes    bool
}

func parseYardRenameArguments(arguments []string) (yardRenameInvocation, error) {
	var invocation yardRenameInvocation
	for _, argument := range arguments {
		switch argument {
		case "--check":
			invocation.check = true
		case "--yes", "-y":
			invocation.yes = true
		default:
			if strings.HasPrefix(argument, "-") || invocation.target != "" {
				return invocation, fmt.Errorf("unexpected rename argument %q", argument)
			}
			invocation.target = argument
		}
	}
	if invocation.target == "" {
		return invocation, errors.New("rename expects the new yard name")
	}
	return invocation, nil
}

func (cli *CLI) yardRenameUsage() {
	fmt.Fprintf(cli.options.Stdout, "Usage: %s -Y <yard> rename <new-name> [--check] [--yes]\n\nRename an owner-local yard. The yard ID, projects and native Incus, storage and SSH addresses stay;\nthe yard configuration, its Incus ownership markers and owner records follow the new name.\nControllers follow the rename on their next inventory refresh.\n", cli.options.Program)
}

func (cli *CLI) yardRenameRoots() (string, string, string, error) {
	values := cli.configSourceEnvironment()
	operatorHome := values["SUBYARD_OPERATOR_HOME"]
	home, err := config.ResolveConfigHome(operatorHome, values)
	if err != nil {
		return "", "", "", err
	}
	data := firstNonempty(values["SUBYARD_HOME"], filepath.Join(operatorHome, ".subyard"))
	return home, data, operatorHome, nil
}

// yardRenameEngine wires the native effects. The SSH-agent grant is the old
// name's: a later unlock creates the grant of the new name.
func (cli *CLI) yardRenameEngine(data, operatorHome, old string) yardrename.Engine {
	incusPort, _ := cli.statusPorts()
	engine := yardrename.Engine{
		Warn: func(message string) { fmt.Fprintf(cli.options.Stderr, "warning: %s\n", message) },
		LockAgent: func(ctx context.Context) error {
			return sshagentruntime.Manager{Config: sshagentruntime.Config{Directory: sshagentruntime.Directory(data, old)}}.Lock(ctx)
		},
		RemoveProfiles: func(ctx context.Context, yard string, names []string) error {
			loaded, err := cli.loadRenamedYard(operatorHome, yard)
			if err != nil {
				return err
			}
			definitions, err := profile.Load(cli.options.RepositoryRoot)
			if err != nil {
				return err
			}
			runtime := cli.profileRuntime(loaded)
			for _, definition := range definitions {
				if !slices.Contains(names, definition.Name) {
					continue
				}
				artifacts := []ports.TeardownArtifact{}
				for _, path := range yardManagedPaths(loaded, definition) {
					binding, err := teardownArtifactBinding(path)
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
			loaded, err := cli.loadRenamedYard(operatorHome, yard)
			if err != nil {
				return err
			}
			runtime := cli.profileRuntime(loaded)
			for _, name := range names {
				if err := runtime.ApplyProfileService(ctx, name, nil); err != nil {
					return err
				}
			}
			return nil
		},
		Stores:    cli.yardRenameStores(data, operatorHome),
		Interrupt: cli.options.yardRenameInterrupt,
	}
	// Without the capability the engine refuses a plan that relabels markers.
	if markers, ok := incusPort.(yardMarkers); ok {
		engine.Markers = markers.RenameYardMarkers
	}
	return engine
}

// yardRenameStores are the stores that name yards. A rename keys each by the
// yard's stable ID before its commit point, while only the old name is
// registered.
func (cli *CLI) yardRenameStores(data, operatorHome string) []yardrename.IDKeyedStore {
	return []yardrename.IDKeyedStore{cli.yardRenameNetworkStore(operatorHome), yardrename.EndpointStore(data), cli.yardRenameCredentialStore(operatorHome)}
}

// yardRenameNetworkStore is the host network policy and the yard's network
// ACL label of an owner-local yard.
func (cli *CLI) yardRenameNetworkStore(operatorHome string) yardrename.IDKeyedStore {
	service := func(yard yardrename.YardRef) (*yardnetwork.Service, config.Loaded, error) {
		loaded, err := cli.loadRenamedYard(operatorHome, yard.Name)
		if err != nil || loaded.Context.AccessKind != domain.AccessLocal || yard.Name == "default" {
			return nil, loaded, err
		}
		service := cli.yardRenameNetwork(loaded.Context)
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
			network, err := service.RenameReadiness(ctx, networkYard(loaded.Context))
			return yardrename.StoreReadiness{Keyed: network.Keyed, Refusals: network.Refusals,
				Consequence: fmt.Sprintf("key the network links, isolation binding and network ACL label of %s by its stable ID; the enforced rules stay", yard.Name)}, err
		},
		KeyByID: func(ctx context.Context, yard yardrename.YardRef) error {
			service, loaded, err := service(yard)
			if err != nil || service == nil {
				return err
			}
			return service.KeyYardByID(ctx, networkYard(loaded.Context))
		},
	}
}

// yardRenameCredentialStore is this host's exclusive credential assignments.
func (cli *CLI) yardRenameCredentialStore(operatorHome string) yardrename.IDKeyedStore {
	runtime := func(yard yardrename.YardRef) (*credentialruntime.Runtime, error) {
		loaded, err := cli.loadRenamedYard(operatorHome, yard.Name)
		if err != nil {
			return nil, err
		}
		return cli.credentialRuntime(loaded)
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

// yardRenameNetwork is the host network policy of the yard a rename keys by
// its stable ID; it holds the host network lock only for its write.
func (cli *CLI) yardRenameNetwork(yard domain.Context) *yardnetwork.Service {
	service := cli.networkService([]domain.Context{yard})
	if service == nil {
		return nil
	}
	if service.Lock == nil {
		service.Lock = networkruntime.HostLock{}
	}
	return service
}

func (cli *CLI) loadRenamedYard(operatorHome, yard string) (config.Loaded, error) {
	return config.Load(config.LoadOptions{Catalog: &cli.catalog, Resources: cli.operationResourceRegistry,
		RepositoryRoot: cli.options.RepositoryRoot, OperatorHome: operatorHome, YardName: yard, Environment: cli.env})
}

// yardManagedPaths are a profile's per-yard state paths of the loaded yard.
func yardManagedPaths(loaded config.Loaded, definition profile.Definition) []string {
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

// yardRenameFacts observes everything a rename plan binds. A plan prepared
// again from fresh facts after confirmation must have the same state digest.
func (cli *CLI) yardRenameFacts(ctx context.Context, home, data, operatorHome, yard, target string) (yardrename.Facts, config.Loaded, error) {
	loaded, err := cli.loadRenamedYard(operatorHome, yard)
	if err != nil {
		return yardrename.Facts{}, loaded, err
	}
	facts := yardrename.Facts{ConfigHome: home, DataHome: data, OperatorHome: operatorHome, Old: yard, New: target,
		Environment: loaded.Environment, Project: loaded.Context.IncusProject, Instance: loaded.Context.YardInstanceName}
	cli.observeYardRenameOwners(ctx, loaded, home, data, operatorHome, target, &facts)
	if loaded.Context.AccessKind == domain.AccessLocal && yard != "default" {
		incusPort, _ := cli.statusPorts()
		if markers, ok := incusPort.(yardMarkers); !ok {
			facts.Refusals = append(facts.Refusals, errors.New("yard rename requires the Incus yard marker runtime"))
		} else {
			// The project markers move even when the instance is absent.
			found, err := markers.InspectYardMarkers(ctx, facts.Project, facts.Instance, yard, target)
			facts.InstanceFound = found
			if err != nil {
				facts.Refusals = append(facts.Refusals, err)
			}
		}
		facts.Refusals = append(facts.Refusals, cli.yardRenamePersistRefusals(ctx, loaded, incusPort)...)
	}
	return facts, loaded, nil
}

// pendingPersistReader lists the persist transfers whose guest descriptor
// names the yard; the rename waits until init finishes them.
type pendingPersistReader interface {
	PendingPersistTransfers(context.Context) ([]string, error)
}

// yardRenamePersistRefusals refuses a rename of a running yard while a persist
// transfer recorded under its current name is pending in the guest.
func (cli *CLI) yardRenamePersistRefusals(ctx context.Context, loaded config.Loaded, incusPort ports.Incus) []error {
	instance, err := incusPort.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
	if errors.Is(err, ports.ErrInstanceNotFound) || err == nil && !strings.EqualFold(instance.Status, "running") {
		return nil
	}
	if err != nil {
		return []error{fmt.Errorf("read instance %s/%s: %w", loaded.Context.IncusProject, loaded.Context.YardInstanceName, err)}
	}
	reader, ok := cli.initPlatform(loaded, nil).(pendingPersistReader)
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

// runYardRename runs before the selected yard's configuration is loaded: an
// interrupted rename may have moved the yard between its two names.
func (cli *CLI) runYardRename(ctx context.Context, yard string, arguments []string, yes bool) int {
	if grammar.HelpRequested(arguments) {
		cli.yardRenameUsage()
		return 0
	}
	invocation, err := parseYardRenameArguments(arguments)
	if err != nil {
		cli.errorf("rename: %v", err)
		cli.yardRenameUsage()
		return 2
	}
	invocation.yes = invocation.yes || yes || cli.env["ASSUME_YES"] == "1"
	home, data, operatorHome, err := cli.yardRenameRoots()
	if err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	pending, isPending, err := yardrename.Pending(home)
	if err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	if isPending {
		if pending.New != invocation.target || yard != pending.Old && yard != pending.New {
			cli.errorf("rename: yard rename %s -> %s is pending; run yard -Y %s rename %s to finish it first", pending.Old, pending.New, pending.Old, pending.New)
			return 1
		}
		if invocation.check {
			fmt.Fprintf(cli.options.Stdout, "Yard rename %s -> %s is pending; run the command without --check to finish it.\n", pending.Old, pending.New)
			return 1
		}
		// Recovery takes the same owner mutation and release locks as Apply.
		unlock, err := cli.lockYardRename(ctx, config.Loaded{Context: domain.Context{Paths: domain.RuntimePaths{ConfigHome: home, DataHome: data}}})
		if err != nil {
			cli.errorf("rename recovery: %v", err)
			return 1
		}
		_, committed, err := cli.yardRenameEngine(data, operatorHome, pending.Old).Recover(ctx, home)
		unlock()
		if err != nil {
			cli.errorf("rename recovery: %v", err)
			return 1
		}
		if committed {
			fmt.Fprintf(cli.options.Stdout, "Yard renamed: %s -> %s\n", pending.Old, pending.New)
			return 0
		}
		fmt.Fprintf(cli.options.Stdout, "Interrupted yard rename %s -> %s rolled back; renaming again.\n", pending.Old, pending.New)
		yard = pending.Old
	}
	facts, loaded, err := cli.yardRenameFacts(ctx, home, data, operatorHome, yard, invocation.target)
	if err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	plan, err := yardrename.Prepare(facts)
	if err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	consequences := plan.Consequences()
	if invocation.check {
		for _, consequence := range consequences {
			fmt.Fprintln(cli.options.Stdout, "  - "+consequence)
		}
		fmt.Fprintf(cli.options.Stdout, "Yard %s can be renamed to %s.\n", plan.Old, plan.New)
		return 0
	}
	confirmed := plan.StateDigest()
	cli.ensureOperationID()
	if _, err := cli.operationOrchestrator(cli.env["SUBYARD_OPERATION_ID"], loaded, nil, nil).PlanAction(ctx, loaded.Context, "yard rename", domain.RemoteOnController, "yard.rename", domain.ActionDelta{Changed: true, Consequences: consequences}, invocation.yes); err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	unlock, err := cli.lockYardRename(ctx, loaded)
	if err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	defer unlock()
	// The consent covers exactly the observed state: observe again under the
	// owner and release locks and refuse a plan whose state digest changed.
	fresh, _, err := cli.yardRenameFacts(ctx, home, data, operatorHome, yard, invocation.target)
	if err == nil {
		var again yardrename.Plan
		if again, err = yardrename.Prepare(fresh); err == nil && again.StateDigest() != confirmed {
			err = fmt.Errorf("%w: yard %s changed after confirmation; review the new plan", domain.ErrPlanStale, yard)
		}
	}
	if err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	if err := cli.yardRenameEngine(data, operatorHome, plan.Old).Apply(ctx, plan); err != nil {
		if errors.Is(err, domain.ErrPlanStale) {
			cli.errorf("rename: %v; the yard was not renamed, review the new plan", err)
			return 1
		}
		cli.errorf("rename: %v; run yard -Y %s rename %s again to finish or roll back", err, plan.Old, plan.New)
		return 1
	}
	fmt.Fprintf(cli.options.Stdout, "Yard renamed: %s -> %s (yard ID %s)\n", plan.Old, plan.New, plan.ID)
	return 0
}

// lockYardRename takes the owner mutation barrier and the release
// transition store lock that every rename apply and recovery holds.
func (cli *CLI) lockYardRename(ctx context.Context, loaded config.Loaded) (func(), error) {
	release, err := cli.admitOwnerWrite(ctx, loaded)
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

// observeYardRenameOwners records the facts only the command can observe:
// profile services and credentials that follow the rename, and refusals. Each
// check is independent; a failed read is its own refusal.
func (cli *CLI) observeYardRenameOwners(ctx context.Context, loaded config.Loaded, home, data, operatorHome, target string, facts *yardrename.Facts) {
	var refusals []error
	defer func() { facts.Refusals = append(facts.Refusals, refusals...) }()
	yard := loaded.Context.YardName
	if _, core := cli.manifest.Lookup(target); core {
		refusals = append(refusals, fmt.Errorf("yard name %s is a yard command name", target))
	} else if _, resource := cli.resources.Lookup(target); resource {
		refusals = append(refusals, fmt.Errorf("yard name %s is a profile command name", target))
	}
	definitions, err := profile.Load(cli.options.RepositoryRoot)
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
		for _, path := range yardManagedPaths(loaded, definition) {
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
	keyed, storeRefusals := yardrename.ObserveStores(ctx, cli.yardRenameStores(data, operatorHome), yardrename.YardRef{Name: yard, ID: id})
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
	if journals, err := hardCleanupJournalPaths(data); err != nil {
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

// refusePendingYardRename gates every other mutating command while a rename
// journal exists; the rename command itself finishes or rolls it back.
func (cli *CLI) refusePendingYardRename(family command.Family, readOnly bool) (int, bool) {
	if readOnly || family == command.FamilyYardRename || family == command.FamilyHelp {
		return 0, false
	}
	home, _, _, err := cli.yardRenameRoots()
	if err != nil {
		return 0, false
	}
	plan, pending, err := yardrename.Pending(home)
	if err != nil {
		cli.errorf("yard rename journal: %v", err)
		return 1, true
	}
	if pending {
		cli.errorf("yard rename %s -> %s is pending; run yard -Y %s rename %s to finish it", plan.Old, plan.New, plan.Old, plan.New)
		return 1, true
	}
	return 0, false
}

// inspectYardRename reports a pending rename journal in yard check.
func inspectYardRename(home string) []domain.Inspected {
	plan, pending, err := yardrename.Pending(home)
	result := domain.InspectionRead("journals.yard-rename.read", "config", err)
	if pending {
		result = append(result, domain.Inspected{Key: "journals.yard-rename", State: domain.InspectedBlocked, Resource: yardrename.JournalPath(home),
			Message: fmt.Sprintf("yard rename %s -> %s is pending", plan.Old, plan.New), Next: fmt.Sprintf("yard -Y %s rename %s", plan.Old, plan.New)})
	}
	return result
}
