package cli

import (
	"fmt"

	"github.com/Subyard/Subyard/internal/application/projects"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
)

// runFamily runs a family whose invocation the stages did not complete:
// its native runner, or the family's usage when no runner applies.
func (cli *CLI) runFamily(inv *invocation, loaded config.Loaded, projectRun *projects.Execution) (int, bool) {
	ctx, definition, commandArguments, explicit, yes := inv.ctx, inv.definition, inv.args, inv.explicit, inv.yes
	switch definition.Family {
	case command.FamilyClientProjects:
		cli.clientProjectsUsage(definition)
		return 0, true
	case command.FamilyCheck:
		return cli.runHostCheck(ctx, loaded, commandArguments), true
	case command.FamilySecurity:
		return cli.runSecurity(ctx, loaded, commandArguments), true
	case command.FamilyKeys:
		return cli.runKeys(ctx, loaded, definition, commandArguments), true
	case command.FamilySSHAgent:
		return cli.runSSHAgent(ctx, loaded, definition, commandArguments), true
	case command.FamilyUpdate:
		return cli.runUpdate(ctx, loaded, definition, commandArguments), true
	case command.FamilyAccess:
		fmt.Fprintf(cli.options.Stdout, "Usage: %s access %s\n", cli.options.Program, grammar.AccessUsage)
		return 0, true
	case command.FamilyIntegration:
		fmt.Fprintf(cli.options.Stdout, "Usage: %s integration enable|disable <id> | status [id] [--json]\n", cli.options.Program)
		return 0, true
	case command.FamilyProfile:
		fmt.Fprintf(cli.options.Stdout, "Usage: %s profile list [--json] | enable|disable <id> [--scope shared|host|yard] [--local|--git] [--yes] | setup|status <id> [--yes] [--json]\n", cli.options.Program)
		fmt.Fprintln(cli.options.Stdout, "Manage a profile that declares an owner service, without general yard initialization.")
		fmt.Fprintln(cli.options.Stdout, "Enable and disable require an existing running yard; only that profile's owner/guest hook runs.")
		fmt.Fprintln(cli.options.Stdout, "They record the change in ENVIRONMENT_PROFILES_ADD or ENVIRONMENT_PROFILES_REMOVE of this yard, or edit its own ENVIRONMENT_PROFILES list when it has one.")
		fmt.Fprintln(cli.options.Stdout, "--scope host or shared records it at that level instead; both reach only the yard default. --git saves it in the registered settings repository, so that shared additions and removals reach your other machines. The profile's service changes only in this yard.")
		fmt.Fprintln(cli.options.Stdout, "List shows which settings level selects or removes each profile, and what it overrides.")
		fmt.Fprintln(cli.options.Stdout, "Enable offers missing setup interactively. Setup prepares the owner connection separately, even while the yard is stopped.")
		fmt.Fprintln(cli.options.Stdout, "Run setup on the owner host. --yes and non-interactive commands require an existing protected connection. Programs give the setup fields with --field NAME=VALUE over yard rpc --protected-input.")
		fmt.Fprintln(cli.options.Stdout, "Disable preserves shared credentials. Status reports selection, connection and observed runtime; --json applies only to list and status.")
		return 0, true
	case command.FamilyConfig:
		return cli.runConfig(ctx, loaded, commandArguments), true
	case command.FamilyStatus:
		return cli.runStatus(ctx, loaded, explicit, commandArguments), true
	case command.FamilySpace:
		return cli.runSpace(ctx, loaded, explicit, commandArguments), true
	case command.FamilyInfo:
		if len(commandArguments) != 0 {
			cli.errorf("_info takes no arguments")
			return 2, true
		}
		return cli.runOwnerInfo(ctx, loaded), true
	case command.FamilyYards:
		return cli.runYards(ctx, loaded, commandArguments), true
	case command.FamilyHost:
		return cli.runHost(ctx, loaded, commandArguments), true
	case command.FamilyAuthorize:
		return cli.runAuthorize(ctx, loaded, commandArguments), true
	case command.FamilyLogs:
		return cli.runLogs(ctx, loaded, commandArguments), true
	case command.FamilyUsage:
		return cli.runUsage(ctx, loaded, commandArguments), true
	case command.FamilyShell:
		return cli.runShell(ctx, loaded, commandArguments, projectRun), true
	case command.FamilyList:
		return cli.runProjectList(ctx, loaded, explicit, commandArguments), true
	case command.FamilyState:
		return cli.runProjectState(ctx, loaded, commandArguments, false), true
	case command.FamilyProjectState:
		return cli.runProjectState(ctx, loaded, commandArguments, true), true
	case command.FamilyRemote:
		fmt.Fprintf(cli.options.Stdout, "Usage: %s remote add <name> <user@host> [--yard <yard>] | repair-key <name> | remove <name> | list\n", cli.options.Program)
		return 0, true
	case command.FamilyProject, command.FamilyProjectEnv:
		fmt.Fprintf(cli.options.Stdout, "Usage: %s %s\n", cli.options.Program, definition.Display)
		return 0, true
	case command.FamilyInit:
		fmt.Fprintf(cli.options.Stdout, "Usage: %s init [--configs | --reset | --profile <name> | --adopt] [--yes]\n", cli.options.Program)
		fmt.Fprintln(cli.options.Stdout, "\nWith -Y <new-name>, plain init creates a local yard with no environment profiles or coding tools and chooses an available owner-local SSH port.\nExisting yards retain their saved settings and selections; --profile creates a new yard from a named-yard preset.")
		fmt.Fprintln(cli.options.Stdout, "\n--adopt registers an assessed existing local yard, then completes ordinary initialization under the same reviewed plan and confirmation. Compatibility migrations retain persistent data and desired power; any required temporary restart asks for separate later confirmation. Unproven shared infrastructure and host namespaces remain preserved.\nInteractive init offers initial setup declared by selected profiles.\nLeave a setup field empty to skip; --yes and non-interactive runs leave profile settings unchanged.")
		return 0, true
	case command.FamilyLifecycle:
		fmt.Fprintf(cli.options.Stdout, "Usage: %s %s\n", cli.options.Program, definition.Display)
		return 0, true
	case command.FamilyProvision:
		fmt.Fprintf(cli.options.Stdout, "Usage: %s provision [profile [--scope shared|host|yard] | --list]\n", cli.options.Program)
		fmt.Fprintln(cli.options.Stdout, "With a profile, reconcile prerequisites and install its toolchain under one confirmation.")
		fmt.Fprintln(cli.options.Stdout, "A new profile is recorded in this yard's local ENVIRONMENT_PROFILES_ADD, or in its own ENVIRONMENT_PROFILES list when it has one. --scope records it for this host or for the shared settings instead; both reach only the yard default.")
		fmt.Fprintln(cli.options.Stdout, "Use config set ENVIRONMENT_PROFILES_ADD with --scope shared --git to add a profile on every machine that syncs the settings repository.")
		fmt.Fprintln(cli.options.Stdout, "Existing profiles are preserved. Profiles without an install hook only reconcile the yard; dedicated-role restrictions still apply.")
		fmt.Fprintln(cli.options.Stdout, "Without a profile, install the selected toolchains without changing profile selection. --list lists available install hooks.")
		return 0, true
	case command.FamilyService:
		fmt.Fprintf(cli.options.Stdout, "Usage: %s service <register|install|start|stop|update|remove> ID [--owner ID] [--pool ID] [--yard NAME] [--yes]\n", cli.options.Program)
		return 0, true
	case command.FamilyTestVMs:
		fmt.Fprintf(cli.options.Stdout,
			"Usage: %s test-vms [--owner ID] [--pool ID] <logs [-n N] [-f] [--slot N] | status [--json] | refresh subyard-pair|android-test [--image debian-13|ubuntu-24.04|ubuntu-26.04] | revoke --slot N | recover --slot N | retire-legacy --slot N>\n",
			cli.options.Program)
		return 0, true
	case command.FamilyTeardown:
		fmt.Fprintf(cli.options.Stdout, "Usage: %s teardown [--keep-data | --reset-config | --full] [--yes]\n", cli.options.Program)
		fmt.Fprintln(cli.options.Stdout, "  --reset-config  remove selected local settings after cleanup; suppress previous nonlocal yard fallback")
		return 0, true
	case command.FamilyCleanup:
		fmt.Fprintf(cli.options.Stdout, "Usage: %s cleanup [--soft | --hard] [--yes]\n", cli.options.Program)
		fmt.Fprintln(cli.options.Stdout, "Default --soft clears only explicitly declared disposable profile caches in the selected live yard. Cache roots and permissions remain. An active build may need a retry.")
		fmt.Fprintln(cli.options.Stdout, "--hard independently backs up registered projects, deletes and recreates the selected environment, then restores projects and registrations. Other guest data is discarded. An interruption retains the backup and recovery checkpoint.")
		return 0, true
	case command.FamilyResource:
		resourceArguments := commandArguments
		if yes && len(resourceArguments) != 0 && resourceArguments[0] == "--yes" {
			resourceArguments = resourceArguments[1:]
		}
		if len(resourceArguments) == 0 {
			cli.errorf("'svc' needs a resource name or command (see '%s --resources')", cli.options.Program)
			return 2, true
		}
		selected, ok := cli.resources.Lookup(resourceArguments[0])
		if !ok {
			cli.errorf("unknown resource %q (see '%s --resources')", resourceArguments[0], cli.options.Program)
			return 2, true
		}
		return cli.runResourceCommand(
			ctx, loaded, selected, resourceArguments[1:],
			yes || cli.env["ASSUME_YES"] == "1",
		), true
	}
	return 0, false
}
