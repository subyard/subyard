// Package grammar reads the yard command line. It parses the global options,
// and classifies each command invocation into a typed Request: every fact the
// invocation stages decide by. Stages read the Request, never argv; handler
// leaves still parse their own payload, Request.Args, until their feature
// moves behind a typed request.
package grammar

import (
	"cmp"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/resource"
)

// Globals are the options before the command name; TakeYard adds a yard
// selected after it.
type Globals struct {
	Yard     string
	Explicit bool
	Yes      bool
	// Rest is the command name and its arguments.
	Rest []string
	// JSON is a bare --json token anywhere on the command line, global
	// options included. C2-QUIRK: owner service refusals follow it.
	JSON bool
}

// ParseGlobals reads the global options; the inherited yard applies when none
// is selected.
func ParseGlobals(arguments []string, inheritedYard string) (Globals, error) {
	globals := Globals{Yard: inheritedYard, JSON: JSONToken(arguments)}
	for len(arguments) != 0 {
		switch {
		case arguments[0] == "-Y" || arguments[0] == "--yard":
			if len(arguments) < 2 {
				return Globals{}, fmt.Errorf("unknown option %q", arguments[0])
			}
			if err := globals.selectYard(arguments[1]); err != nil {
				return Globals{}, err
			}
			arguments = arguments[2:]
		case strings.HasPrefix(arguments[0], "--yard="):
			if err := globals.selectYard(strings.TrimPrefix(arguments[0], "--yard=")); err != nil {
				return Globals{}, err
			}
			arguments = arguments[1:]
		case strings.HasPrefix(arguments[0], "@") && len(arguments[0]) > 1:
			if err := globals.selectYard(strings.TrimPrefix(arguments[0], "@")); err != nil {
				return Globals{}, err
			}
			arguments = arguments[1:]
		case arguments[0] == "-y" || arguments[0] == "--yes":
			globals.Yes, arguments = true, arguments[1:]
		default:
			if globals.Yard == "" {
				globals.Yard = "default"
			}
			globals.Rest = arguments
			return globals, nil
		}
	}
	if globals.Yard == "" {
		globals.Yard = "default"
	}
	return globals, nil
}

// selectYard records a selected yard. Naming the same yard again is harmless;
// two different yards are refused, and so is an empty name, such as an unset
// shell variable, which must not mean the default yard.
func (globals *Globals) selectYard(yard string) error {
	if yard == "" {
		return errors.New("the yard name is empty; name a yard or leave the option out")
	}
	if globals.Explicit && globals.Yard != yard {
		return fmt.Errorf("two yards are selected: %q and %q; name one", globals.Yard, yard)
	}
	globals.Yard, globals.Explicit = yard, true
	return nil
}

// YardAfterCommand reports a command that takes the yard selector after its
// name too. Internal commands and commands with their own owner or yard
// selection do not, and neither does usage, whose arguments all belong to
// ccusage. A resource command, which has no core definition, does.
func YardAfterCommand(definition command.Definition) bool {
	return definition.Visibility != command.VisibilityHidden && definition.Family != command.FamilyUsage &&
		!slices.Contains(definition.Options, "--yard") && !slices.Contains(definition.Options, "--owner")
}

// TakeYard moves a yard selector after the command name out of the command
// arguments and selects its yard, as the leading form does. It reads only
// arguments that certainly are the command's own: it stops at "--", at the verb
// of a resource command, whose handler owns the rest, and at an option the
// command table does not declare, which may take a value. A selector behind
// that point stays an argument, for the command to refuse or pass on.
func (globals *Globals) TakeYard(definition command.Definition) error {
	if !YardAfterCommand(definition) {
		return nil
	}
	arguments := globals.Rest
	end := len(arguments)
	if separator := slices.Index(arguments, "--"); separator >= 0 {
		end = separator
	}
	kept := []string{arguments[0]}
	var positional []string
	index := 1
scan:
	for ; index < end; index++ {
		argument := arguments[index]
		option, value, inline := strings.Cut(argument, "=")
		declared := slices.Contains(definition.Options, option) || slices.Contains(definition.Unlisted, option)
		switch {
		case argument == "-y" || argument == "--yes" || argument == "-h" || argument == "--help":
		case slices.Contains(definition.Values, option) && !inline && index+1 < end:
			kept = append(kept, argument)
			index++
		case declared:
		case configValueNext(definition.Family, positional):
			positional = append(positional, argument)
		case argument == "-Y" || argument == "--yard":
			if index+1 == end {
				return fmt.Errorf("unknown option %q", argument)
			}
			index++
			if err := globals.selectYard(arguments[index]); err != nil {
				return err
			}
			continue
		case option == "--yard":
			if err := globals.selectYard(value); err != nil {
				return err
			}
			continue
		case strings.HasPrefix(argument, "-") || definition.Family == command.FamilyNone:
			break scan
		default:
			positional = append(positional, argument)
		}
		kept = append(kept, arguments[index])
	}
	globals.Rest = append(kept, arguments[index:]...)
	return nil
}

// configValueNext reports that the next config argument is the free value of
// the setting before it, which may look like an option.
func configValueNext(family command.Family, positional []string) bool {
	return family == command.FamilyConfig && len(positional)%2 == 0 && len(positional) != 0 &&
		slices.Contains([]string{"set", "import", "repair-alias", "reduce-selection"}, positional[0])
}

// Early is a dispatch that completes before the release gate.
type Early int

const (
	EarlyNone Early = iota
	// Before the selected yard is published to the environment.
	EarlyNetworkHelp
	EarlyProfileCompletion
	// After the selected yard is published to the environment.
	EarlyCurrentMigration
	EarlyHostRename // handled only when the host command owns the rename
	EarlyYardRename
	EarlyConfigRepairAlias
	EarlyConfigReduceSelection
	EarlyConfigValidate
	EarlyInstallationCheck
	EarlyHelp
	EarlyRPC
	EarlyMigrate
	EarlyReleaseTransition
	EarlyHostLogs
)

// Request is one classified command invocation.
type Request struct {
	Family command.Family
	Name   string
	// Args are the command arguments: the handler's payload.
	Args []string
	Help bool
	// AssumeYes is consent before the first separator.
	AssumeYes bool
	// ReadOnlyVerb is the family's verb-level reader classification.
	ReadOnlyVerb       bool
	RegistrationRepair bool
	// ConfigSync is a config sync; SyncCheck and SyncStatus are its readers.
	ConfigSync, SyncCheck, SyncStatus bool
	// CleanupHard is cleanup --hard, which owns its release admission.
	CleanupHard bool
	// Full is teardown --full. C2-QUIRK: the bare token decides, as before.
	Full bool
	// CheckToken is a bare --check token anywhere in the arguments.
	// Update admission uses UpdateCheck to identify a valid check flag.
	CheckToken bool
	// HostLogs reads host update, audit or RPC history.
	HostLogs bool
	// TestVMLogs reads the broker log.
	TestVMLogs bool
	// Shared changes shared owner configuration or runtime.
	Shared    bool
	Early     Early
	EarlyArgs []string
	// Attempt is the recovery verb an admitted invocation performs.
	Attempt domain.Verb
}

// verbReads is the reader class the command table declares for a family's verb.
func verbReads(family command.Family, verb string) bool {
	return command.VerbReads(strings.TrimPrefix(family.String(), "@"), verb)
}

// Classify reads one core invocation.
func Classify(definition command.Definition, arguments []string, explicit bool) Request {
	request := Request{
		Family: definition.Family, Name: definition.Name, Args: arguments,
		Help: HelpRequested(arguments), AssumeYes: AssumeYes(arguments),
		CheckToken: CheckToken(arguments),
		HostLogs:   HostLogs(arguments), TestVMLogs: TestVMLogs(arguments),
	}
	switch definition.Family {
	case command.FamilyAccess:
		parsed, err := ParseAccess(arguments)
		request.ReadOnlyVerb = err == nil && verbReads(command.FamilyAccess, parsed.Verb)
	case command.FamilyClientProjects:
		request.ReadOnlyVerb = true
	case command.FamilyHost:
		request.ReadOnlyVerb = HostReadOnly(arguments)
	case command.FamilyYardRename:
		request.ReadOnlyVerb = request.CheckToken
	case command.FamilyKeys:
		request.ReadOnlyVerb = keysReadOnly(definition, arguments)
	case command.FamilyConfig:
		request.ConfigSync, request.SyncCheck, request.SyncStatus = ConfigSync(arguments)
		request.ReadOnlyVerb = ConfigReadOnly(arguments) || request.SyncCheck || request.SyncStatus
		request.RegistrationRepair = ConfigRegistrationRepair(arguments)
	case command.FamilyTestVMs:
		// C2-QUIRK: logs reads only as the first argument; after the owner
		// selection options, it is no reader.
		verb := TestVMVerb(arguments)
		request.ReadOnlyVerb = request.TestVMLogs || verb != "logs" && verbReads(command.FamilyTestVMs, verb)
	case command.FamilyIntegration:
		parsed, err := ParseIntegration(arguments)
		request.ReadOnlyVerb = err == nil && verbReads(command.FamilyIntegration, parsed.Verb)
	case command.FamilyProfile:
		parsed, err := ParseProfile(arguments)
		request.ReadOnlyVerb = err == nil && verbReads(command.FamilyProfile, parsed.Verb)
	case command.FamilyProjectState:
		request.ReadOnlyVerb = len(arguments) > 0 && (arguments[0] == "check-role" || arguments[0] == "preview")
	case command.FamilyNetwork:
		request.ReadOnlyVerb = len(arguments) > 0 && verbReads(command.FamilyNetwork, arguments[0])
	case command.FamilyUpdate:
		request.ReadOnlyVerb = UpdateCheck(arguments)
	case command.FamilySSHAgent:
		// Revocation must remain available during release recovery. Treat it like a
		// reader only for preflight; its own typed action still audits the bounded
		// mutation and never grants access. Help and refused arguments read too:
		// the handler only prints them.
		parsed, err := ParseSSHAgent(arguments)
		request.ReadOnlyVerb = err != nil || parsed.Help || verbReads(command.FamilySSHAgent, parsed.Verb)
	case command.FamilyCleanup:
		request.CleanupHard = slices.Contains(arguments, "--hard")
	case command.FamilyTeardown:
		request.Full = TeardownFull(arguments)
	}
	request.Shared = SharedChange(definition.Family, arguments)
	request.Early, request.EarlyArgs = early(definition, arguments, explicit, request.Help)
	request.Attempt = Attempt(definition.Family, definition.Name, arguments)
	return request
}

// SharedChange reports a command that changes shared owner configuration or
// runtime, which outdates every yard's snapshot.
func SharedChange(family command.Family, arguments []string) bool {
	switch family {
	case command.FamilyUpdate, command.FamilyCurrentMigration, command.FamilyHost, command.FamilyConfig:
		return true
	case command.FamilyTeardown:
		return TeardownFull(arguments)
	}
	return false
}

// Only the primary keys command has the exclusive-zone reader; internal keys
// entrypoints select a different native action through Arg0.
func keysReadOnly(definition command.Definition, arguments []string) bool {
	if definition.Name != "keys" || definition.Arg0 != "" {
		return false
	}
	arguments = WithoutConsent(arguments)
	return len(arguments) == 2 && arguments[0] == "check-exclusive"
}

func early(definition command.Definition, arguments []string, explicit, help bool) (Early, []string) {
	switch definition.Family {
	case command.FamilyCheck:
		// Only check --host is the forwarded host preflight of a selected yard.
		if !slices.Contains(arguments, "--host") {
			return EarlyInstallationCheck, nil
		}
	case command.FamilyNetwork:
		if help {
			return EarlyNetworkHelp, nil
		}
	case command.FamilyList:
		// Profile completion needs only shipped native inventory, before owner,
		// network, power or selected-yard observations.
		if len(arguments) == 1 && arguments[0] == "--complete-profiles" {
			return EarlyProfileCompletion, nil
		}
	case command.FamilyCurrentMigration:
		return EarlyCurrentMigration, nil
	case command.FamilyHost:
		return EarlyHostRename, nil
	case command.FamilyYardRename:
		return EarlyYardRename, nil
	case command.FamilyConfig:
		switch action, rest := ConfigEarly(arguments); action {
		case "repair-alias":
			return EarlyConfigRepairAlias, rest
		case "reduce-selection":
			return EarlyConfigReduceSelection, rest
		case "validate":
			return EarlyConfigValidate, rest
		}
	case command.FamilyHelp:
		return EarlyHelp, nil
	case command.FamilyRPC:
		return EarlyRPC, nil
	case command.FamilyMigrate:
		return EarlyMigrate, nil
	case command.FamilyReleaseTransition:
		return EarlyReleaseTransition, nil
	case command.FamilyLogs:
		if !explicit && HostLogs(arguments) {
			return EarlyHostLogs, nil
		}
	}
	return EarlyNone, nil
}

// Attempt is the recovery verb of an invocation a non-ready gate admitted.
func Attempt(family command.Family, name string, arguments []string) domain.Verb {
	switch family {
	case command.FamilyInit:
		return domain.VerbInit
	case command.FamilyConfig:
		if verbs := ConfigVerbs(arguments); len(verbs) != 0 && verbs[0] == "apply" {
			return domain.VerbConfigApply
		}
	case command.FamilyCurrentMigration:
		if !slices.Contains(arguments, "--check") {
			return domain.VerbMigrate
		}
		return domain.VerbMigrateCheck
	case command.FamilyLifecycle:
		if name == "start" {
			return domain.VerbStart
		}
		if name == "stop" && slices.Contains(arguments, "--force") {
			return domain.VerbStopForce
		}
	}
	return domain.VerbNone
}

// TeardownFull reports a request to remove the whole installation.
func TeardownFull(arguments []string) bool {
	return slices.Contains(arguments, "--full")
}

// CheckToken reports a bare --check token anywhere in the arguments.
func CheckToken(arguments []string) bool {
	return slices.Contains(arguments, "--check")
}

// JSONToken reports a bare --json token anywhere in the arguments.
func JSONToken(arguments []string) bool {
	return slices.Contains(arguments, "--json")
}

// ConsentToken reports a --yes or -y token anywhere in the arguments.
// C2-QUIRK: unlike AssumeYes, it also reads past the first separator; the
// release repairs that run in place of a refused command consent by it.
func ConsentToken(arguments []string) bool {
	return slices.Contains(arguments, "--yes") || slices.Contains(arguments, "-y")
}

// ProvisionList reports provision --list or -l anywhere in the arguments.
func ProvisionList(arguments []string) bool {
	return slices.Contains(arguments, "--list") || slices.Contains(arguments, "-l")
}

// OfflineToken reports a bare --offline token anywhere in the arguments.
func OfflineToken(arguments []string) bool {
	return slices.Contains(arguments, "--offline")
}

// HelpRequested reports a help option anywhere in the arguments.
func HelpRequested(arguments []string) bool {
	for _, argument := range arguments {
		if argument == "-h" || argument == "--help" {
			return true
		}
	}
	return false
}

// AssumeYes reports consent; the first separator starts opaque handler
// arguments, including consent-like flags that cannot authorize the
// enclosing command.
func AssumeYes(arguments []string) bool {
	for _, argument := range arguments {
		if argument == "--" {
			break
		}
		if argument == "--yes" || argument == "-y" {
			return true
		}
	}
	return false
}

// WithoutConsent drops every consent flag.
func WithoutConsent(arguments []string) []string {
	result := make([]string, 0, len(arguments))
	for _, argument := range arguments {
		if argument != "-y" && argument != "--yes" {
			result = append(result, argument)
		}
	}
	return result
}

// ConfigVerbs are the config arguments after a leading consent flag.
func ConfigVerbs(arguments []string) []string {
	if len(arguments) > 0 && (arguments[0] == "--yes" || arguments[0] == "-y") {
		return arguments[1:]
	}
	return arguments
}

// ConfigReadOnly classifies config by the subcommand that owns execution.
// Invalid arguments to these readers can only produce usage errors; later
// tokens never select a writer.
func ConfigReadOnly(arguments []string) bool {
	arguments = ConfigVerbs(arguments)
	if len(arguments) == 0 {
		return true
	}
	return verbReads(command.FamilyConfig, arguments[0]) ||
		arguments[0] == "sync" && len(arguments) > 1 && (arguments[1] == "path" || arguments[1] == "help")
}

// ConfigEarly is the config action dispatched before the gate and its
// arguments, which keep a leading consent flag for the repairs.
func ConfigEarly(arguments []string) (string, []string) {
	yes := false
	if len(arguments) != 0 && (arguments[0] == "--yes" || arguments[0] == "-y") {
		yes = true
		arguments = arguments[1:]
	}
	if len(arguments) == 0 {
		return "", nil
	}
	rest := arguments[1:]
	if yes && (arguments[0] == "repair-alias" || arguments[0] == "reduce-selection") {
		rest = append(slices.Clone(rest), "--yes")
	}
	return arguments[0], rest
}

// ConfigRegistrationRepair is config repair-registration.
func ConfigRegistrationRepair(arguments []string) bool {
	arguments = ConfigVerbs(arguments)
	return len(arguments) > 0 && arguments[0] == "repair-registration"
}

// ConfigSync reports a config sync, and whether it is the check or status reader.
func ConfigSync(arguments []string) (bool, bool, bool) {
	arguments = ConfigVerbs(arguments)
	if len(arguments) == 0 {
		return false, false, false
	}
	switch arguments[0] {
	case "sync":
		if len(arguments) >= 2 {
			switch arguments[1] {
			case "status":
				return true, false, true
			case "help", "--help", "-h", "path":
				return false, false, false
			case "pull", "push", "connect":
				// Only the bare sync parser has --check; these verbs read it, if
				// at all, as an option value, such as push -m --check.
				return true, false, false
			}
		}
		// The bare sync parser takes no option values: a --check token is the
		// flag. A shape it would refuse is no reader.
		check := false
		for _, argument := range arguments[1:] {
			switch argument {
			case "--check":
				check = true
			case "--adopt", "--apply", "-y", "--yes":
			default:
				if strings.HasPrefix(argument, "-") {
					return true, false, false
				}
			}
		}
		return true, check, false
	default:
		return false, false, false
	}
}

// ConfigSyncStatus is the argument list of config sync status.
func ConfigSyncStatus(arguments []string) []string {
	arguments = ConfigVerbs(arguments)
	if len(arguments) >= 2 && arguments[0] == "sync" && arguments[1] == "status" {
		return arguments[2:]
	}
	return nil
}

// HostReadOnly is host help, bare host and a reader verb alone (host list).
func HostReadOnly(arguments []string) bool {
	arguments = WithoutConsent(arguments)
	return len(arguments) == 0 || HelpRequested(arguments) || (len(arguments) == 1 && verbReads(command.FamilyHost, arguments[0]))
}

// Host is a change of owner host registrations or of the local owner's identity.
type Host struct {
	Verb, Target string
	// SourceHostID names the preserved source subtree of a rename.
	SourceHostID string
}

func ParseHost(arguments []string) (Host, error) {
	var host Host
	if len(arguments) == 4 && arguments[0] == "rename" && arguments[2] == "--source-host-id" {
		host.SourceHostID = arguments[3]
		arguments = arguments[:2]
	}
	if len(arguments) != 2 {
		return host, errors.New("host expects add <owner-endpoint>, list, rename, remove or repair")
	}
	host.Verb, host.Target = arguments[0], arguments[1]
	if !slices.Contains([]string{"add", "rename", "remove", "repair"}, host.Verb) {
		return host, fmt.Errorf("unknown host subcommand %q", host.Verb)
	}
	return host, nil
}

// TestVMLogs is test-vms logs.
func TestVMLogs(arguments []string) bool {
	for _, argument := range arguments {
		if argument == "-y" || argument == "--yes" {
			continue
		}
		return argument == "logs"
	}
	return false
}

// TestVMStatus is test-vms status, after the owner selection options.
func TestVMStatus(arguments []string) bool {
	return TestVMVerb(arguments) == "status"
}

// TestVMVerb is the first test-vms argument after consent and the owner
// selection options.
func TestVMVerb(arguments []string) string {
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		if argument == "-y" || argument == "--yes" {
			continue
		}
		if argument == "--owner" || argument == "--pool" || argument == "--expect-owner" {
			index++
			continue
		}
		return argument
	}
	return ""
}

// HostLogs is logs of host update, audit, RPC or run history.
func HostLogs(arguments []string) bool {
	return slices.Contains(arguments, "--updates") || slices.Contains(arguments, "--audit") || slices.Contains(arguments, "--rpc") ||
		slices.Contains(arguments, "--runs")
}

// UpdateCheck reports update --check as the update option parser reads it:
// the value of --channel, --version or --runtime-root is never an option, so
// update --version --check is not a check.
func UpdateCheck(arguments []string) bool {
	check := false
	for index := 0; index < len(arguments); index++ {
		switch arguments[index] {
		case "--channel", "--version", "--runtime-root":
			index++
		case "--check":
			check = true
		}
	}
	return check
}

// KeysExact selects public metadata workflows. Protected input
// and internal exchanges keep their dedicated owner-local transport.
func KeysExact(definition command.Definition, arguments []string) bool {
	if definition.Name != "keys" || definition.Arg0 != "" {
		return false
	}
	arguments = WithoutConsent(arguments)
	if len(arguments) == 0 {
		return false
	}
	switch arguments[0] {
	case "rollback", "revoke", "delete", "materialize", "sync", "trust", "untrust", "move":
		return true
	case "resolve":
		return slices.Contains(arguments[1:], "--choose") && !slices.Contains(arguments[1:], "--rotate")
	case "auto-sync":
		return len(arguments) > 1 && (arguments[1] == "pause" || arguments[1] == "resume")
	default:
		return false
	}
}

// KeysProtected is a keys invocation that reads protected credential input.
func KeysProtected(arguments []string) bool {
	arguments = WithoutConsent(arguments)
	if len(arguments) == 0 {
		return false
	}
	switch arguments[0] {
	case "add", "rotate":
		return true
	case "resolve":
		return slices.Contains(arguments[1:], "--rotate")
	default:
		return false
	}
}

// KeysOwnerFile is a keys invocation whose value is a file on the owner host;
// it needs no input and plans like a metadata workflow.
func KeysOwnerFile(definition command.Definition, arguments []string) bool {
	if definition.Name != "keys" || definition.Arg0 != "" {
		return false
	}
	arguments = WithoutConsent(arguments)
	if len(arguments) != 0 && arguments[0] == "import" {
		return !slices.Contains(arguments, "--dry-run")
	}
	return KeysProtected(arguments) && slices.Contains(arguments, "--file") && !slices.Contains(arguments, "--choose")
}

// KeysInput is a keys invocation that reads its value from protected input.
func KeysInput(definition command.Definition, arguments []string) bool {
	return definition.Name == "keys" && definition.Arg0 == "" && KeysProtected(arguments) &&
		!slices.Contains(arguments, "--file") && !slices.Contains(arguments, "--choose")
}

// Profile is a profile invocation.
type Profile struct {
	Verb, ID string
	JSON     bool
	// Scope is the settings level that enable and disable edit.
	Scope string
	Git   bool
	// Fields are the NAME=VALUE setup fields of a protected-input setup.
	Fields []string
}

func ParseProfile(arguments []string) (Profile, error) {
	var request Profile
	var positional []string
	local := false
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		switch argument {
		case "--yes", "-y":
		case "--scope":
			if index++; request.Scope != "" || index == len(arguments) || !ProfileScope(arguments[index]) {
				return request, errors.New("--scope accepts one of shared, host or yard")
			}
			request.Scope = arguments[index]
		case "--field":
			if index++; index == len(arguments) || !strings.Contains(arguments[index], "=") {
				return request, errors.New("--field accepts NAME=VALUE")
			}
			request.Fields = append(request.Fields, arguments[index])
		case "--local":
			local = true
		case "--git":
			request.Git = true
		case "--json":
			request.JSON = true
		default:
			positional = append(positional, argument)
		}
	}
	if (request.Scope != "" || local || request.Git) && (len(positional) == 0 || positional[0] != "enable" && positional[0] != "disable") {
		return request, errors.New("--scope, --local and --git apply only to profile enable and disable")
	}
	if local && request.Git {
		return request, errors.New("--local and --git are mutually exclusive")
	}
	request.Scope = cmp.Or(request.Scope, "yard")
	if len(positional) == 1 && positional[0] == "list" {
		request.Verb = "list"
		return request, nil
	}
	if len(positional) != 2 || !slices.Contains([]string{"enable", "disable", "setup", "status"}, positional[0]) || !domain.SafeName(positional[1]) || request.JSON && positional[0] != "status" {
		return request, errors.New("usage: profile list | enable|disable <id> [--scope shared|host|yard] [--local|--git] | setup|status <id> [--yes] [--json]")
	}
	if request.Fields != nil && positional[0] != "setup" {
		return request, errors.New("--field applies only to profile setup")
	}
	request.Verb, request.ID = positional[0], positional[1]
	return request, nil
}

// ProfileInput is a profile setup that reads its credential from protected
// input: its fields are arguments, so nothing asks for them.
func ProfileInput(definition command.Definition, arguments []string) bool {
	return definition.Family == command.FamilyProfile && slices.Contains(arguments, "setup") && slices.Contains(arguments, "--field")
}

// ProfileScope reports a settings level that profile changes can edit.
func ProfileScope(scope string) bool {
	return scope == "shared" || scope == "host" || scope == "yard"
}

// Integration is an integration invocation.
type Integration struct {
	Verb, ID string
	JSON     bool
}

func ParseIntegration(arguments []string) (Integration, error) {
	var request Integration
	var positional []string
	for _, argument := range arguments {
		switch argument {
		case "--yes", "-y":
		case "--json":
			request.JSON = true
		default:
			positional = append(positional, argument)
		}
	}
	if len(positional) == 0 {
		return request, errors.New("usage: integration enable|disable <id> | status [id] [--json]")
	}
	request.Verb = positional[0]
	if len(positional) > 1 {
		request.ID = positional[1]
	}
	if len(positional) > 2 || (request.Verb != "status" && request.Verb != "enable" && request.Verb != "disable") || (request.Verb != "status" && (request.ID == "" || request.JSON)) || (request.ID != "" && !domain.SafeName(request.ID)) {
		return request, errors.New("usage: integration enable|disable <id> | status [id] [--json]")
	}
	return request, nil
}

// Resource is a profile resource invocation.
type Resource struct {
	Verb      string
	Arguments []string
	AssumeYes bool
	Help      bool
}

func ParseResource(arguments []string) (Resource, error) {
	invocation := Resource{}
	beforeSeparator := true
	for _, argument := range arguments {
		if beforeSeparator && argument == "--" {
			beforeSeparator = false
			invocation.Arguments = append(invocation.Arguments, argument)
			continue
		}
		if beforeSeparator && (argument == "-y" || argument == "--yes") {
			invocation.AssumeYes = true
			continue
		}
		invocation.Arguments = append(invocation.Arguments, argument)
	}
	if len(invocation.Arguments) == 0 {
		invocation.Help = true
		return invocation, nil
	}
	if invocation.Arguments[0] == "-h" || invocation.Arguments[0] == "--help" ||
		invocation.Arguments[0] == "help" {
		invocation.Help = true
		return invocation, nil
	}
	if invocation.Arguments[0] == "--" {
		return Resource{}, fmt.Errorf("%w: resource verb is required", resource.ErrResourceActionUnknown)
	}
	invocation.Verb = invocation.Arguments[0]
	return invocation, nil
}

// YardRename is a rename of the selected yard.
type YardRename struct {
	Target     string
	Check, Yes bool
}

func ParseYardRename(arguments []string) (YardRename, error) {
	var invocation YardRename
	for _, argument := range arguments {
		switch argument {
		case "--check":
			invocation.Check = true
		case "--yes", "-y":
			invocation.Yes = true
		default:
			if strings.HasPrefix(argument, "-") || invocation.Target != "" {
				return invocation, fmt.Errorf("unexpected rename argument %q", argument)
			}
			invocation.Target = argument
		}
	}
	if invocation.Target == "" {
		return invocation, errors.New("rename expects the new yard name")
	}
	return invocation, nil
}

// ProjectImport is a sync or bind of a host directory.
type ProjectImport struct{ Path, Target, Yard, Name string }

func ParseProjectImport(arguments []string) (ProjectImport, error) {
	request := ProjectImport{Path: "."}
	positional := false
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		switch {
		case argument == "-y" || argument == "--yes":
		case argument == "--target":
			index++
			if index >= len(arguments) || strings.HasPrefix(arguments[index], "-") {
				return ProjectImport{}, domain.UsageError{Cause: errors.New("--target needs yard or a profile")}
			}
			request.Target = arguments[index]
		case strings.HasPrefix(argument, "--target="):
			request.Target = strings.TrimPrefix(argument, "--target=")
		case argument == "--name":
			index++
			if index >= len(arguments) || strings.HasPrefix(arguments[index], "-") {
				return ProjectImport{}, domain.UsageError{Cause: errors.New("--name needs a project name")}
			}
			request.Name = arguments[index]
			if request.Name == "" {
				return ProjectImport{}, domain.UsageError{Cause: errors.New("--name needs a project name")}
			}
		case strings.HasPrefix(argument, "--name="):
			request.Name = strings.TrimPrefix(argument, "--name=")
			if request.Name == "" {
				return ProjectImport{}, domain.UsageError{Cause: errors.New("--name needs a project name")}
			}
		case strings.HasPrefix(argument, "@") && len(argument) > 1:
			request.Yard = strings.TrimPrefix(argument, "@")
		case strings.HasPrefix(argument, "-"):
			return ProjectImport{}, domain.UsageError{Cause: fmt.Errorf("unknown option %q", argument)}
		default:
			if positional {
				return ProjectImport{}, domain.UsageError{Cause: errors.New("only one project path may be selected")}
			}
			request.Path, positional = argument, true
		}
	}
	return request, nil
}

// ProjectClone is a clone of a git source.
type ProjectClone struct {
	URL, Name, Target, Yard string
	ExplicitName            bool
}

func ParseProjectClone(arguments []string) (ProjectClone, error) {
	request := ProjectClone{Target: "yard"}
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		switch {
		case argument == "-y" || argument == "--yes":
		case argument == "--target":
			index++
			if index >= len(arguments) || strings.HasPrefix(arguments[index], "-") {
				return ProjectClone{}, domain.UsageError{Cause: errors.New("--target needs yard or a profile")}
			}
			request.Target = arguments[index]
		case strings.HasPrefix(argument, "--target="):
			request.Target = strings.TrimPrefix(argument, "--target=")
		case argument == "--name":
			index++
			if index >= len(arguments) || strings.HasPrefix(arguments[index], "-") {
				return ProjectClone{}, domain.UsageError{Cause: errors.New("--name needs a project name")}
			}
			request.Name, request.ExplicitName = arguments[index], true
			if request.Name == "" {
				return ProjectClone{}, domain.UsageError{Cause: errors.New("--name needs a project name")}
			}
		case strings.HasPrefix(argument, "--name="):
			request.Name, request.ExplicitName = strings.TrimPrefix(argument, "--name="), true
			if request.Name == "" {
				return ProjectClone{}, domain.UsageError{Cause: errors.New("--name needs a project name")}
			}
		case strings.HasPrefix(argument, "@") && len(argument) > 1:
			request.Yard = strings.TrimPrefix(argument, "@")
		case strings.HasPrefix(argument, "-"):
			return ProjectClone{}, domain.UsageError{Cause: fmt.Errorf("unknown option %q", argument)}
		case request.URL == "":
			request.URL = argument
		case request.Name == "":
			request.Name, request.ExplicitName = argument, true
		default:
			return ProjectClone{}, domain.UsageError{Cause: errors.New("too many clone arguments")}
		}
	}
	if request.URL == "" {
		return ProjectClone{}, domain.UsageError{Cause: errors.New("clone needs a git URL")}
	}
	return request, nil
}

// ParseProjectSelector returns the project an existing-project command names,
// if the command needs one.
func ParseProjectSelector(name string, arguments []string) (string, bool, error) {
	selector := ""
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		if argument == "--" {
			break
		}
		switch argument {
		case "-y", "--yes", "--soft", "--purge", "--root", "--rebuild":
			continue
		case "-h", "--help":
			return "", false, nil
		}
		if strings.HasPrefix(argument, "-") {
			return "", false, domain.UsageError{Cause: fmt.Errorf("unknown option %q", argument)}
		}
		if selector != "" {
			return "", false, domain.UsageError{Cause: errors.New("only one project may be selected")}
		}
		selector = argument
	}
	if selector == "" {
		if name == "shell" {
			return "", false, nil
		}
		selector = "."
	}
	return selector, true, nil
}

// ProjectFlags are the options of a command on an existing project.
type ProjectFlags struct{ Soft, Purge, Rebuild bool }

func ParseProjectFlags(arguments []string) ProjectFlags {
	return ProjectFlags{
		Soft: slices.Contains(arguments, "--soft"), Purge: slices.Contains(arguments, "--purge"),
		Rebuild: slices.Contains(arguments, "--rebuild"),
	}
}

// ReplaceProjectSelector puts a project ID in place of the selector.
func ReplaceProjectSelector(name string, arguments []string, id string) []string {
	result := append([]string(nil), arguments...)
	for index, argument := range result {
		if argument == "--" {
			break
		}
		if argument == "-y" || argument == "--yes" || argument == "--root" || argument == "--rebuild" {
			continue
		}
		if !strings.HasPrefix(argument, "-") {
			result[index] = id
			return result
		}
	}
	if name != "shell" {
		result = append(result, id)
	}
	return result
}

// ClientProjects exports the projects of a yard to a desktop client.
type ClientProjects struct {
	Open, Check bool
	ConfigPath  string
}

func ParseClientProjects(arguments []string) (ClientProjects, error) {
	var request ClientProjects
	verb := ""
	for index := 0; index < len(arguments); index++ {
		switch argument := arguments[index]; argument {
		case "--yes", "-y":
		case "--check":
			request.Check = true
		case "--config":
			index++
			if index == len(arguments) || request.ConfigPath != "" || !filepath.IsAbs(arguments[index]) {
				return request, errors.New("--config requires one absolute GUI configuration path")
			}
			request.ConfigPath = arguments[index]
		case "export", "open":
			if verb != "" {
				return request, errors.New("choose exactly one action: export or open")
			}
			verb = argument
			request.Open = argument == "open"
		default:
			return request, fmt.Errorf("unexpected argument %q; use export|open [--check] [--config PATH]", argument)
		}
	}
	if verb == "" {
		return request, errors.New("choose an action: export or open")
	}
	return request, nil
}
