package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/application/yards"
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

	"github.com/Subyard/Subyard/internal/adapters/configmaterial"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasegate"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/safefs"
	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/uninstall"
)

type configTarget struct {
	installed *installedConfigurationEvidence
	Name      string
	Loaded    config.Loaded
}

type configTargetAssessment struct {
	NativeOwner             string
	Target                  configTarget
	State                   string
	Changed                 bool
	DesiredFingerprint      string
	MaterializedFingerprint string
	Differences             []domain.ConfigurationDifference
	// StoppedInstance is the read behind a "stopped" state; it reaches no fingerprint.
	StoppedInstance *ports.InstanceInfo
	// Files are a running yard's observed config files; instance is its identity.
	Files    []configmaterial.File `json:",omitempty"`
	running  bool
	instance string
	// refusal is the plan's refusal of this yard alone: a file it cannot
	// replace. The other yards of the plan are still refreshed.
	refusal error
}

type configTargetSelector func() ([]configTarget, error)

type configAsset struct {
	OwnedFormat     string
	Setting         string
	Name            string
	Source          string
	Destination     string
	Scope           string
	Role            string
	ApprovalSources []string
}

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
		return cli.runConfigSync(ctx, loaded, arguments[1:], assumeYes)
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
			assumeYes = true
		default:
			cli.errorf("config %s: unknown argument %q", action, argument)
			return 2
		}
	}
	switch action {
	case "status", "apply":
	default:
		cli.errorf(
			"config expects fields, show, paths, set, unset, import, edit, status, apply or sync",
		)
		return 2
	}
	targets, err := cli.localConfigTargets(loaded, allLocal)
	if action == "status" {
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
	if err != nil {
		err = domain.CollectRefusals(err, cli.checkNativeTargets(loaded, allLocal, nil))
		cli.errorf("config %s: %v", action, err)
		return 1
	}
	selector := func() ([]configTarget, error) {
		return cli.refreshLocalConfigTargets(loaded, allLocal)
	}
	return cli.applyConfig(ctx, targets, assumeYes, selector)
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

func (cli *CLI) runConfigSync(
	ctx context.Context,
	loaded config.Loaded,
	arguments []string,
	assumeYes bool,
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
		case "connect":
			return cli.runConfigSyncConnect(ctx, loaded, arguments[1:], assumeYes)
		case "path":
			return cli.runConfigSyncPath(ctx, loaded, arguments[1:])
		case "status":
			return cli.runConfigSyncStatus(ctx, loaded, arguments[1:])
		case "pull":
			return cli.runConfigSyncPull(ctx, loaded, arguments[1:], assumeYes)
		case "push":
			return cli.runConfigSyncPush(ctx, loaded, arguments[1:], assumeYes)
		}
	}
	if grammar.HelpRequested(arguments) {
		cli.writeConfigSyncHelp()
		return 0
	}
	if loaded.Context.AccessKind == domain.AccessRemote {
		forwarded := append([]string{"sync"}, arguments...)
		if assumeYes {
			forwarded = append(forwarded, "--yes")
		}
		return cli.forwardRemote(ctx, loaded.Context, "config", forwarded)
	}
	source, check, adopt, materialize := "", false, false, false
	for _, argument := range arguments {
		switch argument {
		case "--check":
			check = true
		case "--adopt":
			adopt = true
		case "--apply":
			materialize = true
		case "-y", "--yes":
			assumeYes = true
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
	if check && materialize {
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
		Adopt: adopt, YardInUse: cli.configSyncYardInUse(loaded),
	}
	plan, err := configsync.BuildPlan(options)
	if err != nil {
		if errors.Is(err, configsync.ErrRecoveryPending) && check {
			cli.errorf("config sync --check: interrupted transaction requires recovery by a normal config sync")
		} else {
			cli.errorf("config sync: %v", err)
		}
		return 1
	}
	writeConfigSyncPlan(cli.options.Stdout, plan)
	if check {
		if plan.NeedsApply() {
			fmt.Fprintln(cli.options.Stdout, "config sync check: changes required")
			return 1
		}
		fmt.Fprintln(cli.options.Stdout, "config sync check: converged")
		return 0
	}
	return cli.runPreparedConfigMutation(ctx, loaded, append([]string{"sync"}, arguments...), assumeYes, func(prepared *preparedCommand) error {
		return prepared.prepareConfigSync(ctx, arguments)
	})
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

type configSyncAdapter struct {
	plan configsync.Plan
}

func (adapter configSyncAdapter) Run(
	_ context.Context,
	request domain.AdapterRequest,
	_ io.Reader,
) (domain.AdapterResult, string, error) {
	if request.Adapter != "config-sync" || request.Action != "apply" {
		return domain.AdapterResult{}, "", errors.New("invalid config sync adapter request")
	}
	if err := configsync.Apply(adapter.plan); err != nil {
		return domain.AdapterResult{}, "", err
	}
	return domain.AdapterResult{
		Schema: 1, OperationID: request.OperationID, Status: "ok",
		Output: map[string]any{"generation": adapter.plan.Generation},
	}, "", nil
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

func (cli *CLI) configSyncYardInUse(loaded config.Loaded) configsync.YardUseProbe {
	return func(name string) (string, bool, error) {
		projectRoot := filepath.Join(
			loaded.Context.Paths.ConfigHome, "yards", name, "projects",
		)
		entries, err := os.ReadDir(projectRoot)
		if err == nil && len(entries) != 0 {
			return "project state exists", true, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", false, err
		}
		target, err := cli.loadInventoryLoaded(name, loaded)
		if err != nil {
			return "", false, err
		}
		incus, _ := cli.statusPorts()
		_, err = incus.Instance(
			context.Background(), target.Context.IncusProject, target.Context.YardInstanceName,
		)
		if err == nil {
			return "managed Incus yard exists", true, nil
		}
		if errors.Is(err, ports.ErrInstanceNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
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
		after, _ := cli.configSyncLocalYards(loaded)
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

// configSyncLocalYards loads the local yards; complete is false when others may
// exist.
func (cli *CLI) configSyncLocalYards(loaded config.Loaded) (result map[string]config.Loaded, complete bool) {
	names, err := config.YardNames(
		loaded.Context.Paths.ConfigHome,
	)
	complete, result = err == nil, map[string]config.Loaded{}
	for _, name := range names {
		target, err := cli.loadInventoryLoaded(name, loaded)
		if err != nil {
			complete = false
		} else if target.Context.AccessKind != domain.AccessRemote {
			result[name] = target
		}
	}
	return result, complete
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
		resolution, configured := effectiveSettingResolution(trace)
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
	targets, err := cli.localConfigTargets(loaded, true)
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

func effectiveSettingResolution(
	trace config.SettingTrace,
) (config.SettingResolution, bool) {
	for _, resolution := range trace.Resolutions {
		if resolution.Status == "effective" {
			return resolution, true
		}
	}
	return config.SettingResolution{}, false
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
	assets, err := effectiveConfigAssets(loaded)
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

func (cli *CLI) localConfigTargets(loaded config.Loaded, allLocal bool) ([]configTarget, error) {
	targets, _, err := cli.configTargets(context.Background(), loaded, allLocal, false)
	return targets, err
}

func (cli *CLI) releaseConfigTargets(ctx context.Context, loaded config.Loaded, allLocal bool) ([]configTarget, error) {
	targets, _, err := cli.configTargets(ctx, loaded, allLocal, true)
	return targets, err
}

func (cli *CLI) configTargets(ctx context.Context, loaded config.Loaded, allLocal, release bool) ([]configTarget, []config.Loaded, error) {
	if !allLocal {
		if release && loaded.Context.YardName == legacyTestYardName {
			return nil, nil, nil
		}
		return []configTarget{{Name: loaded.Context.YardName, Loaded: loaded}}, nil, nil
	}
	names, err := config.YardNames(
		loaded.Context.Paths.ConfigHome,
	)
	if err != nil {
		return nil, nil, err
	}
	if loaded.ProspectiveFiles != nil {
		for _, name := range loaded.ProspectiveFiles.Yards {
			if !domain.SafeName(name) {
				return nil, nil, errors.New("invalid prospective yard name")
			}
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	targets := make([]configTarget, 0, len(names))
	var findings []error
	var addressOnly []config.Loaded
	for _, name := range names {
		if release && name == legacyTestYardName {
			continue
		}
		var targetLoaded config.Loaded
		var err error
		if cli.activation != nil || loaded.ProspectiveFiles != nil {
			targetLoaded, err = cli.resolveReleaseTransitionContext(ctx, name, loaded.Context.Paths.ConfigHome, loaded.ProspectiveFiles)
		} else {
			targetLoaded, err = cli.loadInventoryLoaded(name, loaded)
		}
		if err != nil {
			findings = append(findings, materializedConfigActivationError{err, name, "configuration", "config status", "inspect", loaded.Context.Paths.ConfigHome})
			if release {
				addresses, err := cli.loadNativeTargetContext(name, loaded.Context.Paths.ConfigHome, loaded.ProspectiveFiles, loaded.Context.Paths.ConfigDir)
				if err == nil && addresses.Context.AccessKind != domain.AccessRemote {
					addressOnly = append(addressOnly, addresses)
				}
			}
			continue
		}
		if targetLoaded.Context.AccessKind == domain.AccessRemote {
			continue
		}
		targets = append(targets, configTarget{Name: name, Loaded: targetLoaded})
	}
	return targets, addressOnly, domain.CollectRefusals(findings...)
}

func (cli *CLI) refreshLocalConfigTargets(
	loaded config.Loaded,
	allLocal bool,
) ([]configTarget, error) {
	if allLocal {
		return cli.localConfigTargets(loaded, true)
	}
	refreshed, err := cli.loadInventoryLoaded(loaded.Context.YardName, loaded)
	if err != nil {
		return nil, materializedConfigActivationError{err, loaded.Context.YardName, "configuration", "config status", "inspect", loaded.Context.Paths.ConfigHome}
	}
	return []configTarget{{Name: loaded.Context.YardName, Loaded: refreshed}}, nil
}

func (cli *CLI) configStatus(
	ctx context.Context,
	targets []configTarget,
	checkDrift bool,
	expectedDesired ...map[string]string,
) (map[string]string, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	configHome := targets[0].Loaded.Context.Paths.ConfigHome
	if err := validateManagedConfigTree(configHome); err != nil {
		return nil, err
	}
	legacy, err := legacyConfigInputs(targets[0].Loaded)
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
		assessment, err := cli.assessConfigTarget(ctx, target, checkDrift)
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
			state, stateErr := cli.configDiagnosticState(ctx, target)
			if stateErr != nil {
				findings = append(findings, materializedConfigActivationError{stateErr, target.Name, "installed configuration", "config status", "inspect", configHome})
				continue
			}
			assessment.State = state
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
			diagnostic, err := cli.configInstalledDiagnostic(ctx, target, state)
			for _, difference := range assessment.Differences {
				if !slices.ContainsFunc(diagnostic.Differences, func(existing domain.ConfigurationDifference) bool { return existing.Name == difference.Name }) {
					diagnostic.Differences = append(diagnostic.Differences, difference)
				}
			}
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

func (cli *CLI) applyConfig(
	ctx context.Context,
	targets []configTarget,
	assumeYes bool,
	selector configTargetSelector,
) int {
	execution, err := cli.prepareConfigApply(ctx, targets, selector)
	if err != nil {
		cli.errorf("config apply: %v", err)
		return 1
	}
	definition := nativeConfigCommandDefinition()
	prepared := &preparedCommand{lifecycle: &appoperation.Lifecycle{}, CLI: cli, Definition: definition, Loaded: targets[0].Loaded, Arguments: []string{"apply"}}
	prepared.policy = commandPolicy(definition, prepared.Loaded.Context, prepared.Arguments, nil)
	subject := releasegate.Subject{Declared: true, Member: releasegate.MemberConfig}
	for _, target := range targets {
		subject.Acts = append(subject.Acts, releasegate.YardAction{Yard: target.Name})
	}
	prepared.setGateSubject(subject)
	prepared.attachConfigApply(execution)
	if err := prepared.preparePlan(ctx); err != nil {
		return cli.reportPreparationError(definition, err)
	}
	defer prepared.Close()
	return cli.runPreparedCommand(ctx, prepared, assumeYes)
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
	payload, readErr := io.ReadAll(io.LimitReader(refusalsFile, configmaterial.MaxRefusalReport+1))
	if relayed := configmaterial.DecodeRefusals(yard, payload); readErr == nil && len(relayed) != 0 {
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
	if payload := configmaterial.EncodeRefusals(err); payload != nil {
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
		if !configmaterial.ValidToken(file.Token) {
			return nil, errors.New("invalid configuration consent")
		}
	}
	return &consent, nil
}

func materializationDesired(target configTarget, check bool, reader func(config.MaterializedAsset) ([]byte, error)) (config.MaterializationTarget, []configAsset, [][]byte, error) {
	desired := config.MaterializationTarget{
		Name: target.Name, AccessKind: target.Loaded.Context.AccessKind, YardKind: target.Loaded.Context.YardKind,
		IncusProject: target.Loaded.Context.IncusProject, YardInstanceName: target.Loaded.Context.YardInstanceName,
		DevUser: target.Loaded.Context.DevUser, DevUID: target.Loaded.Context.DevUID,
	}
	if target.Loaded.Context.AccessKind == domain.AccessRemote {
		return desired, nil, nil, nil
	}
	var assets []configAsset
	var preparedAssets []configAsset
	var desiredPayloads [][]byte
	var findings []error
	if check {
		var err error
		assets, err = effectiveConfigAssets(target.Loaded)
		if err != nil {
			return desired, nil, nil, err
		}
		for _, asset := range assets {
			if reader == nil {
				reader = target.Loaded.ProspectiveFiles.ReadAsset
			}
			source := config.MaterializedAsset{Source: asset.Source, ApprovalSources: asset.ApprovalSources}
			payload, sourceErr := source.ReadContent(reader)
			if sourceErr != nil && !os.IsNotExist(sourceErr) {
				findings = append(findings, fmt.Errorf("%s: %w", asset.Name, sourceErr))
				continue
			}
			payload, _, err := config.PrepareMaterializationContent(config.MaterializationConfigAssets, config.MaterializationContent{Present: sourceErr == nil, Payload: payload})
			if err != nil {
				if sourceErr != nil {
					err = sourceErr
				}
				findings = append(findings, fmt.Errorf("%s: %w", asset.Name, err))
				continue
			}
			hostHash := fmt.Sprintf("%x", sha256.Sum256(payload))
			if asset.OwnedFormat != "" {
				hostHash, err = configmaterial.DesiredDigestFor(asset.OwnedFormat, payload)
			}
			if err != nil {
				findings = append(findings, fmt.Errorf("%s: %w", asset.Name, err))
				continue
			}
			desired.Assets = append(desired.Assets, config.DesiredMaterializedArtifact{
				Name: asset.Name, Destination: asset.Destination,
				Scope: asset.Scope, Role: asset.Role, DesiredHash: hostHash, OwnedFormat: asset.OwnedFormat,
			})
			preparedAssets = append(preparedAssets, asset)
			desiredPayloads = append(desiredPayloads, payload)
		}
	}
	return desired, preparedAssets, desiredPayloads, domain.CollectRefusals(findings...)
}

func (cli *CLI) assessConfigTarget(
	ctx context.Context,
	target configTarget,
	check bool,
) (configTargetAssessment, error) {
	desired, assets, desiredPayloads, prepareErr := materializationDesired(target, check, target.Loaded.ProspectiveFiles.ReadAsset)
	nativeOwner := ""
	facts := []config.MaterializedArtifactAssessment{}
	var differences []domain.ConfigurationDifference
	finish := func(state string) (configTargetAssessment, error) {
		assessment, err := config.AssessMaterialization(desired, state, check, facts)
		if err != nil {
			return configTargetAssessment{}, err
		}
		return configTargetAssessment{NativeOwner: nativeOwner, Target: target, State: assessment.State, Changed: assessment.Changed,
			DesiredFingerprint: assessment.DesiredFingerprint, MaterializedFingerprint: assessment.MaterializedFingerprint, Differences: differences}, prepareErr
	}
	if target.Loaded.Context.AccessKind == domain.AccessRemote {
		return finish("remote (settings only; consumers not checked)")
	}
	incus, executor := cli.statusPorts()
	info, err := incus.Instance(ctx, target.Loaded.Context.IncusProject,
		target.Loaded.Context.YardInstanceName)
	if errors.Is(err, ports.ErrInstanceNotFound) {
		return finish("absent")
	}
	if errors.Is(err, os.ErrNotExist) {
		return finish("absent")
	}
	if err != nil {
		return configTargetAssessment{}, domain.CollectRefusals(prepareErr, err)
	}
	nativeOwner = info.Config["user.subyard.name"]
	if err := domain.NativeYardTargetOwnership(target.Loaded.Context, yards.LocalID(target.Loaded.Context), info.Config); err != nil {
		return configTargetAssessment{NativeOwner: nativeOwner}, domain.CollectRefusals(prepareErr, err)
	}
	// Release work leaves a yard whose last init did not finish to that init,
	// like a stopped yard.
	if !strings.EqualFold(info.Status, "running") || cli.noteYardUninitialized(target, info) {
		assessment, err := finish("stopped")
		assessment.StoppedInstance = &info
		return assessment, err
	}
	if !check {
		return finish("running")
	}
	failures := []error{prepareErr}
	// One observation of each config file gives its convergence, its consent
	// token and the refusals that config apply, init, sync and status report.
	wanted := make([]configmaterial.Desired, len(assets))
	for index, asset := range assets {
		wanted[index] = configmaterial.Desired{Label: asset.Name, Destination: asset.Destination, Format: asset.OwnedFormat, Payload: desiredPayloads[index]}
	}
	files, err := configmaterial.Observe(ctx, executor, target.Loaded.Context, wanted)
	if err != nil {
		return configTargetAssessment{NativeOwner: nativeOwner, State: "running"}, domain.CollectRefusals(prepareErr, err)
	}
	for index, asset := range assets {
		fact, err := files[index].Assess(desired.Assets[index])
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", asset.Name, err))
			continue
		}
		facts = append(facts, fact)
		if !fact.Converged && asset.Setting != "" {
			known := fact.Snapshot.GuestOutput == "sha256" || strings.HasPrefix(fact.Snapshot.GuestOutput, "owned-")
			kind := domain.ConfigurationContentUnknown
			if known {
				kind = domain.ConfigurationMaterializedChanged
			}
			differences = append(differences, domain.ConfigurationDifference{Name: asset.Setting, Kind: kind})
		}
	}
	if err := domain.CollectRefusals(failures...); err != nil {
		return configTargetAssessment{NativeOwner: nativeOwner, State: "running", Differences: differences}, err
	}
	assessment, err := finish("running")
	assessment.Files, assessment.running, assessment.instance = files, true, info.Config["volatile.uuid"]
	return assessment, err
}

// consent is the guest bytes a confirmed refresh of a running yard may
// replace; a file without a token is the writer's to observe.
func (assessment configTargetAssessment) consent() *ports.ConfigConsent {
	if !assessment.running {
		return nil
	}
	consent := &ports.ConfigConsent{InstanceUUID: assessment.instance, Files: []ports.ConfigFileConsent{}}
	for _, file := range assessment.Files {
		if configmaterial.ValidToken(file.Token) {
			consent.Files = append(consent.Files, ports.ConfigFileConsent{Destination: file.Destination, Token: file.Token})
		}
	}
	return consent
}

// configFileAttention names the files a refresh of the assessed yard
// refuses, each with the operator's step.
func configFileAttention(assessment configTargetAssessment) []string {
	var lines []string
	for _, refusal := range configmaterial.Refusals(assessment.Target.Name, assessment.Files) {
		message, next := refusal.(configmaterial.FileRefusal).ActivationDiagnostic()
		lines = append(lines, "attention: "+message+"; next: "+next)
	}
	return lines
}

func sameConfigTargetSet(
	initial []configTargetAssessment,
	refreshed []configTarget,
) bool {
	if len(initial) != len(refreshed) {
		return false
	}
	names := make(map[string]struct{}, len(initial))
	for _, assessment := range initial {
		if _, duplicate := names[assessment.Target.Name]; duplicate {
			return false
		}
		names[assessment.Target.Name] = struct{}{}
	}
	for _, target := range refreshed {
		if _, exists := names[target.Name]; !exists {
			return false
		}
		delete(names, target.Name)
	}
	return len(names) == 0
}

func effectiveConfigAssets(loaded config.Loaded) ([]configAsset, error) {
	assets, err := config.SelectMaterializationSources(loaded.Environment, loaded.Context.DevUser, config.MaterializationConfigAssets, loaded.Catalog.Integrations()...)
	if err != nil {
		return nil, err
	}
	var result []configAsset
	for _, selected := range assets {
		materialized := selected.Asset
		asset := configAsset{Name: materialized.Name, Setting: materialized.Setting, Source: materialized.Source, Destination: materialized.Destination, OwnedFormat: materialized.OwnedFormat, ApprovalSources: materialized.ApprovalSources}
		if trace, ok := loaded.Settings[materialized.Setting]; ok {
			if resolution, found := effectiveSettingResolution(trace); found {
				asset.Scope, asset.Role = resolution.Scope, resolution.Role
			}
		}
		result = append(result, asset)
	}

	sort.Slice(result, func(left, right int) bool { return result[left].Name < result[right].Name })
	return result, nil
}

func validateManagedConfigTree(root string) error {
	repairManagedConfigTree(root)
	return domain.CollectRefusals(inspectManagedConfigTree(root)...)
}

// repairManagedConfigTree clears group and other write on the operator's own
// config entries before the permission predicate runs. Secrets keep their
// refusal: a writable secret may already have been replaced. Every state the
// repair leaves is reported by inspectManagedConfigTree.
func repairManagedConfigTree(root string) {
	if safefs.RepairPath(root, 0o022) != nil {
		return
	}
	for _, relative := range []string{"config.env", "overrides", "yards", "generated"} {
		_ = filepath.WalkDir(filepath.Join(root, relative), func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if err := safefs.RepairPath(path, 0o022); err != nil && entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		})
	}
}

// configPermissionError is a refused managed config path. Only a group- or
// world-writable path the operator owns has the exact repair chmod go-w.
type configPermissionError struct {
	path      string
	cause     error
	writeable bool
}

func (err *configPermissionError) Error() string { return err.cause.Error() }

func (err *configPermissionError) repair() string {
	if err.writeable {
		return "chmod go-w -- " + shellquote.Word(err.path)
	}
	return ""
}

// configReadError is a managed config path that could not be read; no mode
// repair applies to it.
type configReadError struct {
	path  string
	cause error
}

func (err *configReadError) Error() string { return err.cause.Error() }
func (err *configReadError) Unwrap() error { return err.cause }

// inspectManagedConfigTree applies the config status/apply permission
// predicate and keeps every independent refusal instead of the first one.
func inspectManagedConfigTree(root string) []error {
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return []error{err}
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return []error{errors.New("config root must be a real directory")}
	}
	uid := uint32(os.Getuid())
	var findings []error
	check := func(path string, info os.FileInfo, directory bool) {
		if err := validateConfigOwnerMode(path, info, directory, uid); err != nil {
			stat, ok := info.Sys().(*syscall.Stat_t)
			kind := directory && info.IsDir() || !directory && info.Mode().IsRegular() && ok && stat.Nlink == 1
			findings = append(findings, &configPermissionError{path, err, ok && stat.Uid == uid && kind && info.Mode().Perm()&0o022 != 0})
		}
	}
	check(root, info, true)
	for _, relative := range []string{"config.env", "overrides", "yards", "secrets", "generated"} {
		_ = filepath.WalkDir(filepath.Join(root, relative), func(path string, entry os.DirEntry, walkErr error) error {
			if errors.Is(walkErr, os.ErrNotExist) {
				return filepath.SkipDir
			}
			info, err := os.Lstat(path)
			if walkErr != nil || err != nil {
				findings = append(findings, &configReadError{path, domain.CollectRefusals(walkErr, err)})
				return nil
			}
			check(path, info, entry.IsDir())
			return nil
		})
	}
	return findings
}

func validateConfigOwnerMode(path string, info os.FileInfo, directory bool, uid uint32) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uid {
		return fmt.Errorf("config path is not operator-owned: %s", path)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("config path is a symlink: %s", path)
	}
	if directory {
		if !info.IsDir() {
			return fmt.Errorf("config path is not a directory: %s", path)
		}
		if info.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("config directory is group/world writable: %s", path)
		}
		return nil
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("config path is not a regular file: %s", path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("config file is group/world writable: %s", path)
	}
	return nil
}

func legacyConfigInputs(loaded config.Loaded) ([]string, error) {
	return legacyConfigInputsAt(loaded.Context.Paths.ConfigHome, loaded.Context.Paths.DataHome)
}

// legacyConfigInputsAt lists legacy inputs relative to configHome; it needs
// no loaded yard configuration.
func legacyConfigInputsAt(configHome, dataHome string) ([]string, error) {
	var result []string
	legacyRoot := filepath.Join(configHome, "secrets", "legacy")
	if err := filepath.WalkDir(legacyRoot, func(path string, entry os.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return filepath.SkipDir
		}
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			relative, _ := filepath.Rel(configHome, path)
			result = append(result, relative)
		}
		return nil
	}); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	flat, _ := filepath.Glob(filepath.Join(configHome, "yards", "*.env"))
	for _, path := range flat {
		relative, _ := filepath.Rel(configHome, path)
		result = append(result, relative)
	}
	if info, err := os.Lstat(filepath.Join(dataHome, "operator-overlay")); err == nil && info.IsDir() {
		result = append(result, "legacy-data:operator-overlay (ignored)")
	}
	sort.Strings(result)
	return result, nil
}

func pathWithinCLI(path, root string) bool {
	path, root = filepath.Clean(path), filepath.Clean(root)
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." &&
		!strings.HasPrefix(relative, ".."+string(filepath.Separator))
}
