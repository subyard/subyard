package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/guestconfig"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/uninstall"
)

// Only the exact bounded apply form can request a completed-release repair.
func configApplyInvocation(arguments []string) (bool, bool) {
	if len(arguments) > 0 && (arguments[0] == "--yes" || arguments[0] == "-y") {
		arguments = arguments[1:]
	}
	if len(arguments) == 0 || arguments[0] != "apply" {
		return false, false
	}
	allLocal := false
	for _, argument := range arguments[1:] {
		switch argument {
		case "--all-local":
			allLocal = true
		case "--yes", "-y":
		default:
			return false, false
		}
	}
	return true, allLocal
}

func (cli *CLI) runConfig(ctx context.Context, loaded config.Loaded, arguments []string) int {
	assumeYes := cli.env["ASSUME_YES"] == "1"
	if len(arguments) != 0 && (arguments[0] == "-y" || arguments[0] == "--yes") {
		assumeYes = true
		arguments = arguments[1:]
	}
	if len(arguments) == 0 || grammar.HelpRequested(arguments) {
		fmt.Fprintf(cli.options.Stdout,
			"Usage: %s config fields [SETTING] | show [SETTING] | paths | validate [--all-local] [--json] | repair-alias SETTING VALUE ... --scope <scope> --local [--check] [--yes] | reduce-selection SETTING VALUE --scope <scope> --local [--check] [--yes] | set|unset|import|edit ... --scope <scope> [--local|--git [--pull]] | status [--all-local] | apply [--all-local] [--yes] | sync <command>\n"+
				"  fields  list the typed public settings contract (read-only)\n"+
				"  show    explain effective Subyard settings and their sources (read-only)\n"+
				"  paths   list configuration sources and storage roles (read-only)\n"+
				"  validate  check selected or all local configuration schemas without a successful base load (read-only)\n"+
				"  reduce-selection  during unfinished activation, store only a reduced persistent optional selection; sealed-owner recovery requires separate consent\n"+
				"  repair-alias  canonicalize one to four explicit non-sensitive alias choices in one local scalar file; release readiness requires a separate assessment\n"+
				"  set     save SETTING VALUE pairs in one atomic local write (default/--local) or one commit and push (--git)\n"+
				"  unset   remove a local scalar override or a Git assignment (--git)\n"+
				"          --pull  with set|unset --git: when the checkout is only behind, receive the new commits in the same plan\n"+
				"  import  save a typed file locally or commit/push it (--git)\n"+
				"  edit    edit a typed file with VISUAL/EDITOR; --git commits and pushes\n"+
				"  repair-registration <yard> [--check] [--yes]  preserve a shadowed flat registration in recovery\n"+
				"  status  check materialized file settings in running local yards (read-only)\n"+
				"  apply   refresh materialized file settings in running local yards\n"+
				"  sync    connect, inspect, pull, push committed changes or cache Git settings\n"+
				"  CODING_TOOL_GIT_APPROVAL defaults to off; set prompt to enable managed commit and push prompts after yard init\n",
			cli.options.Program)
		return 0
	}
	action := arguments[0]
	switch action {
	case "fields":
		if len(arguments) > 2 {
			cli.errorf("config fields accepts at most one setting name")
			return 2
		}
		name := ""
		if len(arguments) == 2 {
			name = arguments[1]
		}
		return cli.writeConfigFields(loaded, name)
	case "show":
		if len(arguments) > 2 {
			cli.errorf("config show accepts at most one setting name")
			return 2
		}
		name := ""
		if len(arguments) == 2 {
			name = arguments[1]
		}
		return cli.writeConfigShow(loaded, name)
	case "paths":
		if len(arguments) != 1 {
			cli.errorf("config paths accepts no options")
			return 2
		}
		return cli.writeConfigPaths(loaded)
	case "sync":
		return cli.runConfigSync(ctx, loaded, arguments[1:])
	case "repair-registration":
		return cli.runConfigRegistrationRepair(ctx, loaded, arguments[1:], assumeYes)
	case "set", "unset", "import", "edit":
		return cli.runConfigAuthoring(
			ctx, loaded, action, arguments[1:], assumeYes,
		)
	}
	allLocal := false
	for _, argument := range arguments[1:] {
		switch argument {
		case "--all-local":
			allLocal = true
		case "-y", "--yes":
		default:
			cli.errorf("config %s: unknown argument %q", action, argument)
			return 2
		}
	}
	// A valid apply runs as a prepared command.
	if action != "status" {
		cli.errorf(
			"config expects fields, show, paths, set, unset, import, edit, status, apply or sync",
		)
		return 2
	}
	targets, err := cli.settingsService().LocalTargets(loaded, allLocal)
	owners, statusErr := cli.configStatus(ctx, targets, true)
	err = domain.CollectRefusals(err, cli.checkNativeTargets(loaded, allLocal, owners), statusErr)
	if err == nil && len(targets) == 0 {
		err = errors.New("no local yards selected")
	}
	if err != nil {
		cli.errorf("config status: %v", err)
		return 1
	}
	return 0
}

func (cli *CLI) writeConfigFields(loaded config.Loaded, requested string) int {
	if requested != "" {
		definition, ok := loaded.Catalog.LookupSetting(requested)
		if !ok {
			cli.errorf("config fields: unknown setting %q", requested)
			return 2
		}
		writeSettingDefinition(
			cli.options.Stdout, config.ResolvedSettingDefinition(loaded, definition),
		)
		return 0
	}
	writer := tabwriter.NewWriter(cli.options.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(writer, "SETTING\tKIND\tTYPE\tDEFAULT\tSCOPES\tSYNCABLE\tMERGE\tAPPLIES\tOWNER\tSUMMARY")
	for _, definition := range config.ResolvedSettingCatalog(loaded) {
		defaultValue := "<none>"
		if definition.HasDefault {
			defaultValue = settingDisplayValue(
				definition.Default, definition.Sensitive, true,
			)
		}
		fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			definition.Name, definition.Kind, definition.Type,
			defaultValue, settingScopeList(definition.Scopes), yesNo(definition.Syncable),
			definition.Merge, definition.Application, definition.Owner, definition.Summary)
	}
	_ = writer.Flush()
	fmt.Fprintln(cli.options.Stdout,
		"AGENT_<name>_{CONFIG,RULES,CONFIG_DEST,RULES_DEST,PROVISION,COMMAND,CHECK,DEPENDS,PERSIST} are typed catalog patterns.")
	return 0
}

// runConfigSync runs the sync readers: help, path, status and --check. Every
// other sync is a prepared command, or runs on the owner of a remote yard.
func (cli *CLI) runConfigSync(
	ctx context.Context,
	loaded config.Loaded,
	arguments []string,
) int {
	if len(arguments) != 0 {
		switch arguments[0] {
		case "help":
			if len(arguments) != 1 {
				cli.errorf("config sync help accepts no arguments")
				return 2
			}
			cli.writeConfigSyncHelp()
			return 0
		case "path":
			return cli.runConfigSyncPath(ctx, loaded, arguments[1:])
		case "status":
			return cli.runConfigSyncStatus(ctx, loaded, arguments[1:])
		}
	}
	source, adopt, materialize := "", false, false
	for _, argument := range arguments {
		switch argument {
		case "--adopt":
			adopt = true
		case "--apply":
			materialize = true
		case "--check", "-y", "--yes":
		default:
			if strings.HasPrefix(argument, "-") {
				cli.errorf("config sync: unknown option %q", argument)
				return 2
			}
			if source != "" {
				cli.errorf("config sync accepts exactly one checkout path")
				return 2
			}
			source = argument
		}
	}
	if materialize {
		cli.errorf("config sync: --check and --apply cannot be used together")
		return 2
	}
	if source == "" {
		record, exists, err := configsync.ReadSourceRecord(
			loaded.Context.Paths.ConfigHome,
		)
		if err != nil {
			cli.errorf("config sync: read registered source: %v", err)
			return 1
		}
		if !exists {
			cli.errorf(
				"config sync: no checkout was provided or registered; run %s config sync connect <git-url>",
				cli.options.Program,
			)
			return 2
		}
		source = record.Checkout
	}
	options := configsync.Options{
		SourceRoot: source, ConfigHome: loaded.Context.Paths.ConfigHome,
		RepositoryRoot: cli.options.RepositoryRoot,
		OperatorHome:   loaded.Context.Paths.OperatorHome,
		Environment:    cli.baseEnv, FileSettings: config.SyncableFileMappings(loaded),
		Adopt: adopt, YardInUse: cli.settingsService().YardInUse(loaded),
	}
	plan, err := configsync.BuildPlan(options)
	if err != nil {
		if errors.Is(err, configsync.ErrRecoveryPending) {
			cli.errorf("config sync --check: interrupted transaction requires recovery by a normal config sync")
		} else {
			cli.errorf("config sync: %v", err)
		}
		return 1
	}
	writeConfigSyncPlan(cli.options.Stdout, plan)
	if plan.NeedsApply() {
		fmt.Fprintln(cli.options.Stdout, "config sync check: changes required")
		return 1
	}
	fmt.Fprintln(cli.options.Stdout, "config sync check: converged")
	return 0
}

func (cli *CLI) writeConfigSyncHelp() {
	fmt.Fprintf(cli.options.Stdout,
		"Usage: %s config sync [checkout] [--check] [--adopt] [--apply] [--yes]\n"+
			"       %s config sync connect <git-url> [--host-id ID] [--checkout PATH] [--init] [--apply] [--yes]\n"+
			"       %s config sync path\n"+
			"       %s config sync status [--offline]\n"+
			"       %s config sync pull [--set-aside] [--apply] [--yes]\n"+
			"       %s config sync push [--apply] [--yes]\n\n"+
			"Versioned sync is manual; no background pull or push runs automatically.\n"+
			"  connect  clone, register and import a private Git configuration source\n"+
			"  path     print the registered owner-host checkout path\n"+
			"  status   show registration, Git relation, conflicts and applied generation\n"+
			"  pull     fetch, fast-forward and transactionally import remote settings\n"+
			"           --set-aside  keep local commits and uncommitted files under a local\n"+
			"           name and take the shared version; nothing is deleted or sent\n"+
			"  push     push committed checkout changes to the exact upstream\n"+
			"  --apply  also refresh affected file settings in running local yards\n\n"+
			"Examples:\n"+
			"  %s config sync connect <git-url> --apply\n"+
			"  %s config sync status\n"+
			"  %s config sync pull --apply\n"+
			"  %s config sync push --apply\n\n"+
			"Use config set/unset/import/edit --scope <scope> --git to save one setting,\n"+
			"or several config set SETTING VALUE pairs, with one immediate commit and\n"+
			"push. The default (or --local) saves locally.\n"+
			"Sync refreshes the Git cache and preserves local overrides. Secrets, keys,\n"+
			"project data and runtime state never enter Git settings. Legacy -m is\n"+
			"accepted by sync push, which creates no commits.\n",
		cli.options.Program, cli.options.Program, cli.options.Program,
		cli.options.Program, cli.options.Program, cli.options.Program,
		cli.options.Program, cli.options.Program, cli.options.Program,
		cli.options.Program)
}

func writeConfigSyncPlan(output io.Writer, plan configsync.Plan) {
	fmt.Fprintln(output, "Versioned configuration sync")
	fmt.Fprintf(output, "  source-commit: %s\n", plan.SourceCommit)
	fmt.Fprintf(output, "  source-digest: %s\n", plan.SourceDigest)
	fmt.Fprintf(output, "  owner-host: %s\n", plan.HostID)
	fmt.Fprintf(output, "  generation: %d -> %d\n",
		plan.PreviousGeneration, plan.Generation)
	if plan.InitializeHostID {
		fmt.Fprintln(output, "  initialize: host-id")
	}
	if len(plan.Changes) == 0 {
		if plan.ManifestChanged {
			fmt.Fprintln(output, "  managed paths: unchanged (manifest metadata update)")
		} else {
			fmt.Fprintln(output, "  managed paths: unchanged")
		}
		return
	}
	writer := tabwriter.NewWriter(output, 0, 4, 2, ' ', 0)
	fmt.Fprintln(writer, "  ACTION\tPATH\tDIGEST\tAPPLIES\tDETAIL")
	for _, change := range plan.Changes {
		applications := make([]string, 0, len(change.Applications))
		for _, application := range change.Applications {
			applications = append(applications, string(application))
		}
		detail := change.Detail
		if detail == "" {
			detail = "-"
		}
		fmt.Fprintf(writer, "  %s\t%s\t%s\t%s\t%s\n",
			change.Action, change.Path, configSyncDigestTransition(change),
			strings.Join(applications, ","), detail)
	}
	_ = writer.Flush()
}

func configSyncDigestTransition(change configsync.Change) string {
	short := func(value string) string {
		if value == "" {
			return "-"
		}
		if len(value) > 12 {
			return value[:12]
		}
		return value
	}
	return short(change.BeforeDigest) + "->" + short(change.AfterDigest)
}

func (cli *CLI) writeConfigSyncFollowups(
	loaded config.Loaded,
	plan configsync.Plan,
	materialized bool,
	before map[string]config.Loaded,
) {
	nextCommand := false
	initAll, applyAll, recorded := false, false, false
	initYards, applyYards := map[string]struct{}{}, map[string]struct{}{}
	for _, change := range plan.Changes {
		yard, scoped := configSyncPathYard(change.Path)
		for _, application := range change.Applications {
			switch application {
			case config.SettingNextCommand:
				nextCommand = true
			case config.SettingConfigApply:
				if scoped {
					applyYards[yard] = struct{}{}
				} else {
					applyAll = true
				}
			case config.SettingYardInit:
				// A recorded change is already in the files, so no comparison shows it.
				recorded = recorded || strings.HasPrefix(change.Action, "record-")
				if scoped {
					initYards[yard] = struct{}{}
				} else {
					initAll = true
				}
			}
		}
	}
	// A yard the source renamed stays under its old name until yard rename;
	// init under the new name would create a second yard.
	renames, _ := configsync.PendingYardSourceRenames(loaded.Context.Paths.ConfigHome)
	pendingNew := map[string]bool{}
	for _, rename := range renames {
		pendingNew[rename.New] = true
		delete(initYards, rename.New)
		delete(applyYards, rename.New)
	}
	needsInit := initAll || len(initYards) != 0
	needsApply := applyAll || len(applyYards) != 0
	if !nextCommand && !needsApply && !needsInit && len(renames) == 0 {
		return
	}
	fmt.Fprintln(cli.options.Stdout, "Next actions")
	for _, rename := range renames {
		fmt.Fprintf(cli.options.Stdout, "  yard rename: %s -Y %s rename %s (the source renamed the yard's settings)\n",
			cli.options.Program, rename.Old, rename.New)
	}
	if nextCommand {
		fmt.Fprintln(cli.options.Stdout, "  next command: effective automatically")
	}
	if needsApply && !materialized {
		if applyAll {
			fmt.Fprintf(cli.options.Stdout, "  config apply: %s config apply --all-local\n",
				cli.options.Program)
		} else {
			for _, name := range sortedSet(applyYards) {
				fmt.Fprintf(cli.options.Stdout, "  config apply: %s -Y %s config apply\n",
					cli.options.Program, name)
			}
		}
	}
	if needsInit {
		names := sortedSet(initYards)
		after, _ := cli.settingsService().LocalYards(loaded)
		if initAll {
			names = slices.DeleteFunc(slices.Sorted(maps.Keys(after)), func(name string) bool {
				_, scoped := initYards[name]
				return !scoped && !recorded && !initSettingsChanged(before[name], after[name])
			})
		}
		for _, name := range names {
			if pendingNew[name] {
				continue
			}
			if name == "default" {
				fmt.Fprintf(cli.options.Stdout, "  yard init: %s init\n", cli.options.Program)
			} else {
				fmt.Fprintf(cli.options.Stdout, "  yard init: %s -Y %s init\n",
					cli.options.Program, name)
			}
		}
		cli.writeProfileChanges(before, after)
	}
}

// writeProfileChanges names the profiles that a sync, which installs nothing, selects or drops.
func (cli *CLI) writeProfileChanges(before, after map[string]config.Loaded) {
	missing := func(from, in config.Loaded) string {
		return strings.Join(slices.DeleteFunc(slices.Clone(from.EnvironmentProfiles.Effective), func(name string) bool {
			return slices.Contains(in.EnvironmentProfiles.Effective, name)
		}), ", ")
	}
	for _, name := range slices.Sorted(maps.Keys(after)) {
		if _, known := before[name]; !known {
			continue // a new yard, or one whose previous settings did not load
		}
		if added := missing(after[name], before[name]); added != "" {
			fmt.Fprintf(cli.options.Stdout, "  newly selected profiles in yard %s: %s; not installed yet, a toolchain also needs %s -Y %s provision PROFILE\n",
				name, added, cli.options.Program, name)
		}
		if removed := missing(before[name], after[name]); removed != "" {
			fmt.Fprintf(cli.options.Stdout, "  no longer selected profiles in yard %s: %s\n", name, removed)
		}
	}
}

// initSettingsChanged reports a yard whose effective init settings differ.
func initSettingsChanged(before, after config.Loaded) bool {
	for name, trace := range after.Settings {
		if trace.Application == config.SettingYardInit && trace.EffectiveValue != before.Settings[name].EffectiveValue {
			return true
		}
	}
	return false
}

func configSyncPathYard(path string) (string, bool) {
	path = strings.TrimPrefix(filepath.ToSlash(path), config.GitSettingsRelativePath+"/")
	parts := strings.Split(path, "/")
	if len(parts) >= 3 && parts[0] == "yards" && domain.SafeName(parts[1]) {
		return parts[1], true
	}
	return "", false
}

func sortedSet(values map[string]struct{}) []string {
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func writeSettingDefinition(output io.Writer, definition config.SettingDefinition) {
	fmt.Fprintf(output, "setting: %s\n", definition.Name)
	if definition.Summary != "" {
		fmt.Fprintf(output, "summary: %s\n", definition.Summary)
	}
	fmt.Fprintf(output, "kind: %s\n", definition.Kind)
	fmt.Fprintf(output, "type: %s\n", definition.Type)
	defaultValue := "<none>"
	if definition.HasDefault {
		defaultValue = settingDisplayValue(definition.Default, definition.Sensitive, false)
	}
	fmt.Fprintf(output, "default: %s\n", defaultValue)
	fmt.Fprintf(output, "scopes: %s\n", settingScopeList(definition.Scopes))
	fmt.Fprintf(output, "syncable: %s\n", yesNo(definition.Syncable))
	fmt.Fprintf(output, "sensitive: %s\n", yesNo(definition.Sensitive))
	fmt.Fprintf(output, "merge: %s\n", definition.Merge)
	fmt.Fprintf(output, "applies: %s\n", definition.Application)
	fmt.Fprintf(output, "owner: %s\n", definition.Owner)
	if len(definition.Aliases) != 0 {
		fmt.Fprintf(output, "deprecated-aliases: %s\n", strings.Join(definition.Aliases, ", "))
	}
	if len(definition.Enum) != 0 {
		fmt.Fprintf(output, "values: %s\n", strings.Join(definition.Enum, ", "))
	}
	if definition.Minimum != 0 || definition.Maximum != 0 {
		fmt.Fprintf(output, "range: %d..%d\n", definition.Minimum, definition.Maximum)
	}
}

func settingScopeList(scopes []config.SettingScope) string {
	values := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		values = append(values, string(scope))
	}
	return strings.Join(values, ",")
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

func (cli *CLI) writeConfigShow(loaded config.Loaded, requested string) int {
	if requested != "" {
		name, trace, ok := findSettingTrace(loaded.Settings, requested)
		if !ok {
			cli.errorf("config show: unknown setting %q", requested)
			return 2
		}
		writeSettingTrace(cli.options.Stdout, name, trace)
		printIgnoredAssignments(cli.options.Stdout, "", name, loaded)
		return 0
	}

	writer := tabwriter.NewWriter(cli.options.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(writer, "SETTING\tEFFECTIVE\tSCOPE\tSOURCE\tAPPLIES")
	for _, name := range config.SettingNames(loaded.Settings) {
		trace := loaded.Settings[name]
		resolution, configured := settings.EffectiveResolution(trace)
		if !configured && trace.EffectiveValue == "" {
			continue
		}
		scope, source := "-", "-"
		if configured {
			scope = resolution.Scope
			source = settingResolutionSource(resolution)
		}
		fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\n",
			name, settingDisplayValue(trace.EffectiveValue, trace.Sensitive, true),
			scope, source, trace.Application)
	}
	_ = writer.Flush()
	printIgnoredAssignments(cli.options.Stdout, "", "", loaded)
	return 0
}

// printIgnoredAssignments renders the profile-only assignments the loader
// ignored, optionally for one setting, as configuration state with each exact
// repair. An assignment that several yards see, such as a host one, is
// rendered once.
func printIgnoredAssignments(output io.Writer, indent, setting string, yards ...config.Loaded) {
	seen := map[string]bool{}
	for _, loaded := range yards {
		for _, assignment := range loaded.IgnoredAssignments() {
			if setting != "" && assignment.Name != setting {
				continue
			}
			key := ignoredAssignmentKey(assignment)
			if !seen[key] {
				seen[key] = true
				fmt.Fprintf(output, "%signored: %s\n", indent, assignment)
			}
		}
	}
	printDeprecatedAssignments(output, indent, setting, yards...)
}

// printDeprecatedAssignments renders each deprecated value alias once, with
// the canonical replacement and its exact repair.
func printDeprecatedAssignments(output io.Writer, indent, setting string, yards ...config.Loaded) {
	seen := map[string]bool{}
	for _, loaded := range yards {
		for _, assignment := range loaded.DeprecatedAssignments() {
			if setting != "" && assignment.Name != setting {
				continue
			}
			if key := deprecatedAssignmentKey(assignment); !seen[key] {
				seen[key] = true
				fmt.Fprintf(output, "%sdeprecated: %s\n", indent, assignment)
			}
		}
	}
}

// deprecatedAssignmentKey identifies one source assignment across yards.
func deprecatedAssignmentKey(assignment config.DeprecatedAssignment) string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%d", assignment.Name, assignment.Scope, assignment.Path, assignment.Line)
}

// localIgnoredAssignments returns the ignored assignments of every local yard
// that loaded, in stable order and each source assignment once, together with
// the load refusals of the others. A yard that fails to load hides none of the
// others' state.
func (cli *CLI) localIgnoredAssignments(loaded config.Loaded) ([]config.IgnoredAssignment, error) {
	targets, err := cli.settingsService().LocalTargets(loaded, true)
	var result []config.IgnoredAssignment
	seen := map[string]bool{}
	for _, target := range targets {
		for _, assignment := range target.Loaded.IgnoredAssignments() {
			if key := ignoredAssignmentKey(assignment); !seen[key] {
				seen[key] = true
				result = append(result, assignment)
			}
		}
	}
	return result, err
}

// localConfigurationState is the structured form of localIgnoredAssignments.
// The update check reports a yard load refusal on stderr, beside its report.
func (cli *CLI) localConfigurationState(loaded config.Loaded) []config.ConfigurationState {
	ignored, err := cli.localIgnoredAssignments(loaded)
	if err != nil {
		cli.errorf("configuration state: %v", err)
	}
	var result []config.ConfigurationState
	for _, assignment := range ignored {
		result = append(result, assignment.ConfigurationState())
	}
	return result
}

// ignoredAssignmentKey identifies one source assignment across yards.
func ignoredAssignmentKey(assignment config.IgnoredAssignment) string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%d", assignment.Name, assignment.Scope, assignment.Path, assignment.Line)
}

func findSettingTrace(
	settings map[string]config.SettingTrace,
	requested string,
) (string, config.SettingTrace, bool) {
	if trace, ok := settings[requested]; ok {
		return requested, trace, true
	}
	for name, trace := range settings {
		if strings.EqualFold(name, requested) {
			return name, trace, true
		}
	}
	return "", config.SettingTrace{}, false
}

func writeSettingTrace(output io.Writer, name string, trace config.SettingTrace) {
	fmt.Fprintf(output, "setting: %s\n", name)
	fmt.Fprintf(output, "effective: %s\n",
		settingDisplayValue(trace.EffectiveValue, trace.Sensitive, false))
	fmt.Fprintf(output, "type: %s %s\n", trace.Kind, trace.Type)
	fmt.Fprintf(output, "allowed-scopes: %s\n", settingScopeList(trace.Scopes))
	fmt.Fprintf(output, "syncable: %s\n", yesNo(trace.Syncable))
	fmt.Fprintf(output, "merge: %s\n", trace.Merge)
	fmt.Fprintf(output, "applies: %s\n", trace.Application)
	fmt.Fprintf(output, "owner: %s\n", trace.Owner)
	if len(trace.Aliases) != 0 {
		fmt.Fprintf(output, "deprecated-aliases: %s\n", strings.Join(trace.Aliases, ", "))
	}
	fmt.Fprintln(output, "precedence:")
	writer := tabwriter.NewWriter(output, 0, 4, 2, ' ', 0)
	fmt.Fprintln(writer, "  SCOPE\tROLE\tSOURCE\tVALUE\tSTATUS")
	for _, resolution := range trace.Resolutions {
		value := "<unset>"
		if resolution.Status != "unset" {
			value = settingDisplayValue(resolution.Value, trace.Sensitive, false)
		}
		source := settingResolutionSource(resolution)
		if resolution.Detail != "" {
			source += " (" + resolution.Detail + ")"
		}
		fmt.Fprintf(writer, "  %s\t%s\t%s\t%s\t%s\n",
			resolution.Scope, resolution.Role, source, value, resolution.Status)
	}
	_ = writer.Flush()
}

func settingResolutionSource(resolution config.SettingResolution) string {
	source := resolution.Path
	if source == "" {
		source = resolution.Role
	}
	if resolution.Line > 0 {
		source += fmt.Sprintf(":%d", resolution.Line)
	}
	return source
}

func settingDisplayValue(value string, sensitive, compact bool) string {
	if sensitive {
		return "[redacted]"
	}
	if value == "" {
		return "<unset>"
	}
	value = strings.NewReplacer(
		"\\", "\\\\", "\n", "\\n", "\r", "\\r", "\t", "\\t",
	).Replace(value)
	characters := []rune(value)
	if compact && len(characters) > 72 {
		return string(characters[:69]) + "..."
	}
	return value
}

func (cli *CLI) writeConfigPaths(loaded config.Loaded) int {
	values := loaded.Environment
	fmt.Fprintf(cli.options.Stdout, "shipped-defaults: %s\n", loaded.Context.Paths.ConfigDir)
	fmt.Fprintf(cli.options.Stdout, "configuration-root: %s\n", loaded.Context.Paths.ConfigHome)
	for _, layer := range loaded.ConfigurationLayers {
		state := "missing"
		if layer.Present {
			state = "present"
		}
		label := strings.ReplaceAll(layer.Scope+"-"+layer.Role, " ", "-")
		fmt.Fprintf(cli.options.Stdout, "source %s: %s (%s)\n", label, layer.Path, state)
	}
	for _, layer := range []struct {
		name, key string
	}{
		{"shared-file-settings", "SUBYARD_CONFIG_SHARED_DIR"},
		{"host-file-settings", "SUBYARD_CONFIG_HOST_DIR"},
		{"yard-configuration", "SUBYARD_CONFIG_YARD_DIR"},
		{"secret-inputs", "SUBYARD_CONFIG_SECRETS_DIR"},
		{"generated-consumers", "SUBYARD_CONFIG_GENERATED_DIR"},
	} {
		value := values[layer.key]
		if value == "" {
			value = "-"
		}
		fmt.Fprintf(cli.options.Stdout, "%s: %s\n", layer.name, value)
	}
	fmt.Fprintf(cli.options.Stdout, "credential-ledger: %s\n",
		filepath.Join(loaded.Context.Paths.ConfigHome, "keys"))
	fmt.Fprintf(cli.options.Stdout, "project-state: %s\n", loaded.Context.Paths.StateDir)
	fmt.Fprintf(cli.options.Stdout, "support-tools: %s\n",
		filepath.Join(loaded.Context.Paths.ConfigHome, "tools"))
	syncStatus, err := configsync.ReadStatus(
		loaded.Context.Paths.ConfigHome, cli.baseEnv,
	)
	if err != nil {
		cli.errorf("config paths: %v", err)
		return 1
	}
	hostIDState := "saved"
	if syncStatus.HostIDPending {
		hostIDState = "proposed; saved by first config sync"
	}
	fmt.Fprintf(cli.options.Stdout, "owner-host-id: %s (%s)\n",
		syncStatus.HostID, hostIDState)
	fmt.Fprintf(cli.options.Stdout, "versioned-config-manifest: %s\n",
		syncStatus.ManifestPath)
	sourceRecord, sourceRegistered, err := configsync.ReadSourceRecord(
		loaded.Context.Paths.ConfigHome,
	)
	if err != nil {
		cli.errorf("config paths: %v", err)
		return 1
	}
	if sourceRegistered {
		fmt.Fprintf(cli.options.Stdout, "versioned-config-checkout: %s\n",
			sourceRecord.Checkout)
	} else {
		fmt.Fprintln(cli.options.Stdout, "versioned-config-checkout: <not registered>")
	}
	if syncStatus.ManifestPresent {
		fmt.Fprintf(cli.options.Stdout, "versioned-config-source-commit: %s\n",
			syncStatus.SourceCommit)
		fmt.Fprintf(cli.options.Stdout, "versioned-config-generation: %d\n",
			syncStatus.Generation)
	}
	if syncStatus.RecoveryRequired {
		fmt.Fprintln(cli.options.Stdout, "versioned-config-recovery: required")
	}
	assets, err := settings.EffectiveAssets(loaded)
	if err != nil {
		cli.errorf("config paths: %v", err)
		return 1
	}
	for _, asset := range assets {
		scope, role := asset.Scope, asset.Role
		if scope == "" {
			scope = configPathScope(asset.Source, values)
		}
		if role == "" {
			role = "file setting"
		}
		fmt.Fprintf(cli.options.Stdout,
			"file-setting %s: %s (scope=%s, role=%s, consumer=%s)\n",
			asset.Name, asset.Source, scope, role, asset.Destination)
	}
	return 0
}

func configPathScope(path string, values map[string]string) string {
	for _, layer := range []struct {
		key, name string
	}{
		{"SUBYARD_CONFIG_YARD_DIR", "yard"},
		{"SUBYARD_CONFIG_HOST_DIR", "host"},
		{"SUBYARD_CONFIG_SHARED_DIR", "shared"},
		{"SUBYARD_CONFIG_GENERATED_DIR", "generated"},
		{"SUBYARD_CONFIG_SECRETS_DIR", "secret"},
		{"SUBYARD_CONFIG_DIR", "default"},
	} {
		if root := values[layer.key]; root != "" && pathWithinCLI(path, root) {
			return layer.name
		}
	}
	return "environment-or-external"
}

func (cli *CLI) configStatus(
	ctx context.Context,
	targets []settings.Target,
	checkDrift bool,
	expectedDesired ...map[string]string,
) (map[string]string, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	configHome := targets[0].Loaded.Context.Paths.ConfigHome
	if err := settings.ValidateTree(configHome); err != nil {
		return nil, err
	}
	legacy, err := settings.LegacyInputs(targets[0].Loaded)
	if err != nil {
		return nil, err
	}
	for _, path := range legacy {
		fmt.Fprintf(cli.options.Stdout, "attention: legacy input requires review/import: %s\n", path)
	}
	var drifted []string
	var findings []error
	owners := map[string]string{}
	for _, target := range targets {
		assessment, stateErr, err := cli.settingsService().InspectTarget(ctx, target, checkDrift)
		if assessment.NativeOwner != "" {
			owners[target.Loaded.Context.IncusProject+"/"+target.Loaded.Context.YardInstanceName] = assessment.NativeOwner
		}
		if err != nil {
			findings = append(findings, materializedConfigActivationError{err, target.Name, "materialized config", "config status", "verify", configHome})
			if len(expectedDesired) != 0 {
				continue
			}
			var foreign *domain.NativeTargetRefusal
			if errors.As(err, &foreign) {
				continue
			}
			if stateErr != nil {
				findings = append(findings, materializedConfigActivationError{stateErr, target.Name, "installed configuration", "config status", "inspect", configHome})
				continue
			}
		}
		if len(expectedDesired) != 0 && assessment.DesiredFingerprint != expectedDesired[0][target.Name] {
			findings = append(findings, fmt.Errorf("yard %s: approved desired configuration changed during verification", target.Name))
		}
		state, drift := assessment.State, assessment.Changed
		fmt.Fprintf(cli.options.Stdout, "yard %s materialized-config: %s\n", target.Name, state)
		for _, line := range configFileAttention(assessment) {
			fmt.Fprintln(cli.options.Stdout, line)
		}
		if len(expectedDesired) == 0 {
			diagnostic, err := cli.settingsService().Diagnose(ctx, target, assessment)
			if state != "stopped" && state != "absent" && !strings.HasPrefix(state, "remote") {
				platform := cli.initPlatform(target.Loaded, nil)
				var observations map[string]ports.RuntimeObservation
				var runtimeErr error
				if observer, ok := platform.(interface {
					ObserveProfileRuntimeDiagnostics(context.Context) (map[string]ports.RuntimeObservation, error)
				}); ok {
					observations, runtimeErr = observer.ObserveProfileRuntimeDiagnostics(ctx)
				} else {
					observations, runtimeErr = platform.ObserveProfileRuntimes(ctx)
				}
				for _, id := range slices.Sorted(maps.Keys(observations)) {
					observation := observations[id]
					if observation.State != ports.RuntimeStateStale {
						continue
					}
					owner := &profileRuntimeActivationReconciler{cli: cli, request: releasetransition.ProcessRequest{ConfigHome: configHome}, id: id}
					if pending, err := owner.recordedPending(target, observation); err != nil {
						findings = append(findings, materializedConfigActivationError{err, target.Name, "profile runtimes", "config status", "inspect", configHome})
					} else if pending != nil {
						drift = true
						fmt.Fprintf(cli.options.Stdout, "profile runtime %s pending yard init: %s\n", id, pending.record.Message)
						continue
					}
					if observation.Diagnostics == nil || len(*observation.Diagnostics) == 0 {
						diagnostic.Differences = append(diagnostic.Differences, domain.ConfigurationDifference{Name: id + ".runtime", Kind: domain.ConfigurationStateUnknown})
					}
					if observation.Diagnostics == nil {
						continue
					}
					for _, detail := range *observation.Diagnostics {
						diagnostic.Differences = append(diagnostic.Differences, domain.ConfigurationDifference{Name: detail.Parameter, Installed: detail.Installed, Desired: detail.Desired, InstalledSet: true, DesiredSet: true})
					}
				}
				if runtimeErr != nil {
					findings = append(findings, materializedConfigActivationError{runtimeErr, target.Name, "profile runtimes", "config status", "inspect", configHome})
				}
			}
			if diagnostic.Unavailable != "" || len(diagnostic.Differences) != 0 {
				fmt.Fprintln(cli.options.Stdout, domain.FormatConfigurationDiagnostics([]domain.YardConfigurationDiagnostic{diagnostic}))
			}
			if err != nil {
				findings = append(findings, materializedConfigActivationError{err, target.Name, "installed configuration", "config status", "inspect", configHome})
			}
		}
		if drift {
			drifted = append(drifted, target.Name)
		}
	}
	if len(drifted) != 0 {
		findings = append(findings, fmt.Errorf("materialized agent config drift in yards: %s", strings.Join(drifted, ", ")))
	}
	return owners, domain.CollectRefusals(findings...)
}

type dispatcherConfigApplier struct {
	path        string
	environment map[string]string
	stdout      io.Writer
	stderr      io.Writer
	applyDrift  bool
}

// ApplyConfig runs the refresh child. A config apply child plans and confirms
// for itself. An init --configs child receives the confirmed consent through
// --config-consent-fd, which a binary without compare-and-write rejects as an
// unknown option before it writes anything, and reports the files it refused
// on the descriptor SUBYARD_CONFIG_REFUSALS_FD names, which an older child
// ignores.
func (applier dispatcherConfigApplier) ApplyConfig(ctx context.Context, yard string, consent *ports.ConfigConsent) error {
	arguments := []string{}
	if yard != "" && yard != "default" {
		arguments = append(arguments, "-Y", yard)
	}
	var consentFile, refusalsFile *os.File
	if applier.applyDrift {
		arguments = append(arguments, "config", "apply", "--yes")
	} else {
		arguments = append(arguments, "init", "--configs", "--yes")
		if consent != nil {
			payload, err := json.Marshal(consent)
			if err == nil {
				consentFile, err = unlinkedPrivateFile("subyard-config-consent-*", payload)
			}
			if err != nil {
				return err
			}
			defer consentFile.Close()
		}
		// Without a report file the child still refreshes; it relays nothing.
		if file, err := unlinkedPrivateFile("subyard-config-refusals-*", nil); err == nil {
			refusalsFile = file
			defer refusalsFile.Close()
		}
	}
	command := exec.Command(applier.path, arguments...)
	if consentFile != nil {
		command.Args = append(command.Args, "--config-consent-fd", fmt.Sprint(3+len(command.ExtraFiles)))
		command.ExtraFiles = append(command.ExtraFiles, consentFile)
	}
	if refusalsFile != nil {
		command.Env = append(command.Env, fmt.Sprintf("%s=%d", ConfigRefusalsFDVariable, 3+len(command.ExtraFiles)))
		command.ExtraFiles = append(command.ExtraFiles, refusalsFile)
	}
	command.Env = append(environmentList(applier.environment, map[string]string{"ASSUME_YES": "1"}), command.Env...)
	home := applier.environment["SUBYARD_HOME"]
	if home == "" {
		home = filepath.Join(firstNonempty(applier.environment["SUBYARD_OPERATOR_HOME"], applier.environment["HOME"]), ".subyard")
	}
	owner, err := uninstall.BorrowOwnerLock(home)
	if err != nil {
		return err
	}
	if owner != nil {
		defer owner.Close()
		// Nested init/config apply must retain this operation's owner barrier.
		command.Env = append(command.Env, fmt.Sprintf("SUBYARD_OWNER_LOCK_FD=%d", 3+len(command.ExtraFiles)))
		command.ExtraFiles = append(command.ExtraFiles, owner)
	}
	command.Stdin = strings.NewReader("")
	command.Stdout = applier.stdout
	command.Stderr = applier.stderr
	err = childwork.RunEngine(ctx, command)
	if refusalsFile == nil || !errors.As(err, new(*exec.ExitError)) {
		return err
	}
	// The child's typed file refusals replace its bare exit status; anything
	// else it reports relays nothing.
	if _, seekErr := refusalsFile.Seek(0, io.SeekStart); seekErr != nil {
		return err
	}
	payload, readErr := io.ReadAll(io.LimitReader(refusalsFile, guestconfig.MaxRefusalReport+1))
	if relayed := guestconfig.DecodeRefusals(yard, payload); readErr == nil && len(relayed) != 0 {
		return domain.CollectRefusals(relayed...)
	}
	return err
}

// ConfigRefusalsFDVariable names the descriptor on which an init --configs
// child reports the files it refused to its config apply parent.
const ConfigRefusalsFDVariable = "SUBYARD_CONFIG_REFUSALS_FD"

// CloseConfigRefusalsOnExec keeps the refusal report descriptor that a config
// apply parent passed out of every subprocess; a process calls it first.
func CloseConfigRefusalsOnExec() {
	if fd, err := strconv.Atoi(os.Getenv(ConfigRefusalsFDVariable)); err == nil && fd >= 3 {
		syscall.CloseOnExec(fd)
	}
}

// inheritedConfigRefusals is the report descriptor environment names, which
// no child of this process inherits by name.
func inheritedConfigRefusals(environment map[string]string) *os.File {
	value, inherited := environment[ConfigRefusalsFDVariable]
	delete(environment, ConfigRefusalsFDVariable)
	if fd, err := strconv.Atoi(value); inherited && err == nil && fd >= 3 {
		return os.NewFile(uintptr(fd), "config-refusals")
	}
	return nil
}

// reportConfigRefusals reports, once, the files a failed refresh refused to
// the config apply parent. A report that is not written relays nothing.
func (cli *CLI) reportConfigRefusals(err error) {
	if cli.configRefusals == nil {
		return
	}
	if payload := guestconfig.EncodeRefusals(err); payload != nil {
		_, _ = cli.configRefusals.Write(payload)
	}
	_ = cli.configRefusals.Close()
}

// unlinkedPrivateFile is a file only its descriptor names, holding payload,
// so no pipe buffer bounds what passes through it.
func unlinkedPrivateFile(pattern string, payload []byte) (*os.File, error) {
	file, err := os.CreateTemp("", pattern) //nolint:forbidigo // unlinked descriptor handoff, never published
	if err != nil {
		return nil, err
	}
	_, err = file.Write(payload)
	err = errors.Join(os.Remove(file.Name()), err)
	if err == nil {
		_, err = file.Seek(0, io.SeekStart)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

// maxConfigConsentBytes bounds the consent an init --configs child reads.
const maxConfigConsentBytes = 4 << 20

// readConfigConsent reads the consent a config apply parent passed on fd.
func readConfigConsent(fd int) (*ports.ConfigConsent, error) {
	file := os.NewFile(uintptr(fd), "config-consent")
	if file == nil {
		return nil, errors.New("--config-consent-fd names no open file")
	}
	defer file.Close()
	payload, err := io.ReadAll(io.LimitReader(file, maxConfigConsentBytes+1))
	if err != nil || len(payload) > maxConfigConsentBytes {
		return nil, errors.New("configuration consent is unreadable or too large")
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var consent ports.ConfigConsent
	if err := decoder.Decode(&consent); err != nil || decoder.Decode(&struct{}{}) != io.EOF || consent.Files == nil {
		return nil, errors.New("invalid configuration consent")
	}
	for _, file := range consent.Files {
		if !guestconfig.ValidToken(file.Token) {
			return nil, errors.New("invalid configuration consent")
		}
	}
	return &consent, nil
}

// configFileAttention names the files a refresh of the assessed yard
// refuses, each with the operator's step.
func configFileAttention(assessment settings.Assessment) []string {
	var lines []string
	for _, refusal := range guestconfig.Refusals(assessment.Target.Name, assessment.Files) {
		message, next := refusal.(guestconfig.FileRefusal).ActivationDiagnostic()
		lines = append(lines, "attention: "+message+"; next: "+next)
	}
	return lines
}

func pathWithinCLI(path, root string) bool {
	path, root = filepath.Clean(path), filepath.Clean(root)
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." &&
		!strings.HasPrefix(relative, ".."+string(filepath.Separator))
}
