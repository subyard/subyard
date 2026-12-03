package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/sshagentruntime"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ownerservice"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/yardrename"
)

type yardMarkerRenamer interface {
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
func (cli *CLI) yardRenameEngine(data, old string) yardrename.Engine {
	incusPort, _ := cli.statusPorts()
	engine := yardrename.Engine{LockAgent: func(ctx context.Context) error {
		return sshagentruntime.Manager{Config: sshagentruntime.Config{Directory: sshagentruntime.Directory(data, old)}}.Lock(ctx)
	}}
	if renamer, ok := incusPort.(yardMarkerRenamer); ok {
		engine.Markers = renamer.RenameYardMarkers
	}
	return engine
}

// runYardRename runs before the selected yard's configuration is loaded: an
// interrupted rename may have moved the yard between its two names.
func (cli *CLI) runYardRename(ctx context.Context, yard string, arguments []string, yes bool) int {
	if commandHelpRequested(arguments) {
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
		_, committed, err := cli.yardRenameEngine(data, pending.Old).Recover(ctx, home)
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
	loaded, err := config.Load(config.LoadOptions{Catalog: &cli.catalog, Resources: cli.operationResourceRegistry,
		RepositoryRoot: cli.options.RepositoryRoot, OperatorHome: operatorHome, YardName: yard, Environment: cli.env})
	if err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	facts := yardrename.Facts{ConfigHome: home, DataHome: data, Old: yard, New: invocation.target,
		Environment: loaded.Environment, Project: loaded.Context.IncusProject, Instance: loaded.Context.YardInstanceName,
		Refusals: cli.yardRenameRefusals(ctx, loaded, home, data, invocation.target)}
	if loaded.Context.AccessKind == domain.AccessLocal && yard != "default" {
		incusPort, _ := cli.statusPorts()
		instance, err := incusPort.Instance(ctx, facts.Project, facts.Instance)
		switch {
		case errors.Is(err, ports.ErrInstanceNotFound):
		case err != nil:
			facts.Refusals = append(facts.Refusals, fmt.Errorf("read instance %s/%s: %w", facts.Project, facts.Instance, err))
		default:
			facts.InstanceFound, facts.InstanceMarker = true, instance.Config["user.subyard.name"]
		}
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
	cli.ensureOperationID()
	if _, err := cli.operationOrchestrator(cli.env["SUBYARD_OPERATION_ID"], loaded, nil, nil).PlanAction(ctx, loaded.Context, "yard rename", domain.RemoteOnController, "yard.rename", domain.ActionDelta{Changed: true, Consequences: consequences}, invocation.yes); err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	release, err := cli.admitOwnerWrite(ctx, loaded)
	if err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	defer release()
	store, err := releasetransition.NewPOSIXV2Store(home)
	if err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	unlock, err := store.Lock()
	if err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	defer unlock()
	if err := cli.yardRenameEngine(data, plan.Old).Apply(ctx, plan); err != nil {
		cli.errorf("rename: %v; run yard -Y %s rename %s again to finish or roll back", err, plan.Old, plan.New)
		return 1
	}
	fmt.Fprintf(cli.options.Stdout, "Yard renamed: %s -> %s (yard ID %s)\n", plan.Old, plan.New, plan.ID)
	return 0
}

// yardRenameRefusals are the facts only the command can observe. Each check is
// independent; a failed read is its own refusal.
func (cli *CLI) yardRenameRefusals(ctx context.Context, loaded config.Loaded, home, data, target string) []error {
	var refusals []error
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
		for _, managed := range definition.ManagedPaths {
			if !strings.Contains(managed.Path, "{yard}") {
				continue
			}
			root := data
			if managed.Root == "operator" {
				root = loaded.Context.Paths.OperatorHome
			}
			path := filepath.Join(root, strings.ReplaceAll(managed.Path, "{yard}", yard))
			if _, err := os.Lstat(path); err == nil {
				refusals = append(refusals, fmt.Errorf("profile %s keeps yard state at %s; disable the profile for yard %s before renaming and enable it again afterwards", definition.Name, path, yard))
			} else if !errors.Is(err, os.ErrNotExist) {
				refusals = append(refusals, err)
			}
		}
	}
	if runtime, err := cli.credentialRuntime(loaded); err != nil {
		refusals = append(refusals, err)
	} else if assigned, err := runtime.AssignedToYard(ctx, yard); err != nil {
		refusals = append(refusals, err)
	} else if len(assigned) != 0 {
		refusals = append(refusals, fmt.Errorf("exclusive credentials %s are assigned to yard %s; move them with yard keys move before renaming", strings.Join(assigned, ", "), yard))
	}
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
	return refusals
}

// refusePendingYardRename gates every other mutating command while a rename
// journal exists; the rename command itself finishes or rolls it back.
func (cli *CLI) refusePendingYardRename(handler string, readOnly bool) (int, bool) {
	if readOnly || slices.Contains([]string{"@yard-rename", "@help"}, handler) {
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

// mintSelectedYardIdentity gives a registered owner-local yard without an ID
// (one a configuration sync brought after the release backfill) its ID at its
// first owner-local mutation. Absence is expected state: a failure here
// refuses nothing and the next mutation tries again.
func (cli *CLI) mintSelectedYardIdentity(yard, handler string) {
	if slices.Contains([]string{"@teardown", "@yard-rename", "@release-transition", "@current-migration", "@update", "@help", "@init"}, handler) {
		return
	}
	home, _, _, err := cli.yardRenameRoots()
	if err != nil || !filepath.IsAbs(home) {
		return
	}
	missing, err := config.MissingYardIdentities(home)
	if err != nil || !slices.Contains(missing, firstNonempty(yard, "default")) {
		return
	}
	_, _, _ = config.EnsureYardIdentity(home, firstNonempty(yard, "default"))
}
