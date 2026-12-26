package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Subyard/Subyard/internal/application/cleanup"
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/application/yards"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardrename"
)

func (cli *CLI) yardRenameUsage() {
	fmt.Fprintf(cli.options.Stdout, "Usage: %s -Y <yard> rename <new-name> [--check] [--yes]\n\nRename an owner-local yard. The yard ID, projects and native Incus, storage and SSH addresses stay;\nthe yard configuration, its Incus ownership markers and owner records follow the new name.\nControllers follow the rename on their next inventory refresh.\n", cli.options.Program)
}

func (cli *CLI) yardRenameRoots() (string, string, string, error) {
	values := cli.settingsService().SourceEnvironment()
	operatorHome := values["SUBYARD_OPERATOR_HOME"]
	home, err := config.ResolveConfigHome(operatorHome, values)
	if err != nil {
		return "", "", "", err
	}
	data := firstNonempty(values["SUBYARD_HOME"], filepath.Join(operatorHome, ".subyard"))
	return home, data, operatorHome, nil
}

// yardRenames renames yards of the installation at these roots with this
// invocation's ports.
func (cli *CLI) yardRenames(home, data, operatorHome string) yards.Renames {
	return yards.Renames{
		RepositoryRoot: cli.options.RepositoryRoot,
		ConfigHome:     home, DataHome: data, OperatorHome: operatorHome,
		LoadYard: func(name string) (config.Loaded, error) {
			return config.Load(config.LoadOptions{Catalog: &cli.catalog, Resources: cli.operationResourceRegistry,
				RepositoryRoot: cli.options.RepositoryRoot, OperatorHome: operatorHome, YardName: name, Environment: cli.env})
		},
		Incus: func() ports.IncusReader {
			incusPort, _ := cli.statusPorts()
			return incusPort
		},
		CommandName: func(name string) (bool, bool) {
			_, core := cli.manifest.Lookup(name)
			_, resource := cli.resources.Lookup(name)
			return core, resource
		},
		ProfileServices: func(loaded config.Loaded) yards.ProfileServices { return cli.profileRuntime(loaded) },
		ArtifactBinding: uninstall.ArtifactBinding,
		Network:         cli.yardRenameNetwork,
		Credentials:     cli.yardCredentials,
		PersistTransfers: func(loaded config.Loaded) (yards.PendingPersistReader, bool) {
			reader, ok := cli.initPlatform(loaded, nil).(yards.PendingPersistReader)
			return reader, ok
		},
		LockAgent:    func(ctx context.Context, yard string) error { return cli.native().LockSSHAgent(ctx, data, yard) },
		HardCleanups: func() ([]string, error) { return cleanup.PendingJournals(data) },
		AdmitWrite:   cli.admitOwnerWrite,
		Warn:         func(message string) { fmt.Fprintf(cli.options.Stderr, "warning: %s\n", message) },
		Interrupt:    cli.options.yardRenameInterrupt,
	}
}

func (cli *CLI) yardCredentials(loaded config.Loaded) (yards.Credentials, error) {
	runtime, err := cli.credentialRuntime(loaded)
	if err != nil {
		return nil, err
	}
	return runtime, nil
}

// runYardRename runs before the selected yard's configuration is loaded: an
// interrupted rename may have moved the yard between its two names.
func (cli *CLI) runYardRename(ctx context.Context, yard string, arguments []string, yes bool) int {
	if grammar.HelpRequested(arguments) {
		cli.yardRenameUsage()
		return 0
	}
	invocation, err := grammar.ParseYardRename(arguments)
	if err != nil {
		cli.errorf("rename: %v", err)
		cli.yardRenameUsage()
		return 2
	}
	invocation.Yes = invocation.Yes || yes || cli.env["ASSUME_YES"] == "1"
	home, data, operatorHome, err := cli.yardRenameRoots()
	if err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	renames := cli.yardRenames(home, data, operatorHome)
	pending, isPending, err := yardrename.Pending(home)
	if err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	if isPending {
		if pending.New != invocation.Target || yard != pending.Old && yard != pending.New {
			cli.errorf("rename: yard rename %s -> %s is pending; run yard -Y %s rename %s to finish it first", pending.Old, pending.New, pending.Old, pending.New)
			return 1
		}
		if invocation.Check {
			fmt.Fprintf(cli.options.Stdout, "Yard rename %s -> %s is pending; run the command without --check to finish it.\n", pending.Old, pending.New)
			return 1
		}
		// Recovery takes the same owner mutation and release locks as Apply.
		unlock, err := renames.Lock(ctx, config.Loaded{Context: domain.Context{Paths: domain.RuntimePaths{ConfigHome: home, DataHome: data}}})
		if err != nil {
			cli.errorf("rename recovery: %v", err)
			return 1
		}
		committed := false
		// Only one of the two names has its configuration; its profile services come back.
		current := pending.Old
		if _, statErr := os.Lstat(filepath.Join(home, "yards", pending.New)); statErr == nil {
			current = pending.New
		}
		err = cli.askBeforeHostWork(ctx, cli.options.Stderr, "rename "+pending.New, cli.renameRoot(ctx, renames, current, pending.Profiles, false)...)
		if err == nil {
			_, committed, err = renames.Engine(pending.Old).Recover(ctx, home)
		}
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
	facts, loaded, err := renames.Facts(ctx, yard, invocation.Target)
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
	if invocation.Check {
		for _, consequence := range consequences {
			fmt.Fprintln(cli.options.Stdout, "  - "+consequence)
		}
		fmt.Fprintf(cli.options.Stdout, "Yard %s can be renamed to %s.\n", plan.Old, plan.New)
		return 0
	}
	confirmed := plan.StateDigest()
	cli.ensureOperationID()
	if _, err := cli.operationOrchestrator(cli.operationID(), loaded, nil, nil).PlanAction(ctx, loaded.Context, "yard rename", domain.RemoteOnController, "yard.rename", domain.ActionDelta{Changed: true, Consequences: consequences}, invocation.Yes); err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	unlock, err := renames.Lock(ctx, loaded)
	if err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	defer unlock()
	// The consent covers exactly the observed state: observe again under the
	// owner and release locks and refuse a plan whose state digest changed.
	if err := renames.Recheck(ctx, yard, invocation.Target, confirmed); err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	if err := cli.askBeforeHostWork(ctx, cli.options.Stderr, "rename "+plan.New, cli.renameRoot(ctx, renames, plan.Old, plan.Profiles, true)...); err != nil {
		cli.errorf("rename: %v", err)
		return 1
	}
	if err := renames.Engine(plan.Old).Apply(ctx, plan); err != nil {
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

// renameRoot is what moving the profile services of a yard needs root for, if somebody can
// be asked. A yard that cannot be read counts as root.
func (cli *CLI) renameRoot(ctx context.Context, renames yards.Renames, yard string, names []string, remove bool) []string {
	if len(names) == 0 || !cli.rootPrompts() {
		return nil
	}
	loaded, err := renames.LoadYard(yard)
	if err != nil {
		return []string{"move the profile services of yard " + yard}
	}
	runtime := cli.profileRuntime(loaded)
	var whys []string
	for _, name := range names {
		whys = append(whys, profiles.ServiceRoot(ctx, runtime, name, false))
		if remove {
			whys = append(whys, profiles.ServiceRoot(ctx, runtime, name, true))
		}
	}
	return whys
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
