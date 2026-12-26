package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// configAuthoringDefinition validates the setting for its scope. Operator
// scopes may only remove a profile-only setting, which the loader ignores,
// never assign it.
func configAuthoringDefinition(catalog config.Catalog, action string, scope config.SettingScope, name string, syncable bool) (config.SettingDefinition, error) {
	if action == "set" && catalog.RetiredSetting(name) {
		return config.SettingDefinition{}, configPublicRefusal("setting is retired and can no longer be set")
	}
	if !config.IsProfileOnlySetting(name) || scope == config.ScopeShipped {
		return catalog.ValidateSettingName(scope, name, syncable)
	}
	if action != "unset" {
		return config.SettingDefinition{}, configPublicRefusal(name + " is declared only by environment profiles; select the profile instead")
	}
	return catalog.ValidateSettingName(config.ScopeShipped, name, syncable)
}

func (cli *CLI) runConfigAuthoring(
	ctx context.Context,
	loaded config.Loaded,
	action string,
	arguments []string,
	assumeYes bool,
) int {
	if loaded.Context.AccessKind == domain.AccessRemote {
		forwarded := append([]string{action}, arguments...)
		if assumeYes {
			forwarded = append(forwarded, "--yes")
		}
		return cli.forwardRemote(ctx, loaded.Context, "config", forwarded)
	}
	requests, err := parseConfigAuthoringRequests(action, arguments, assumeYes)
	if err != nil {
		cli.errorf("config %s: %v", action, err)
		return 2
	}
	home := loaded.Context.Paths.ConfigHome
	if len(requests) > 1 {
		if requests[0].Git {
			if err := cli.configGitScalarsRefusal(loaded, requests); err != nil {
				cli.reportConfigRefusal("config "+action, home, err)
				return 2
			}
		}
		return cli.runPreparedConfigMutation(ctx, loaded, append([]string{action}, arguments...), requests[0].AssumeYes, func(prepared *preparedCommand) error {
			return prepared.prepareConfigScalar(ctx, action, arguments, true)
		})
	}
	request := requests[0]
	definition, err := configAuthoringDefinition(loaded.Catalog, action, request.Scope, request.Name, action == "import" || action == "edit")
	if err != nil {
		cli.reportConfigRefusal("config "+action, home, err)
		return 2
	}
	if !request.Git {
		if err := config.CheckLocalSettingsWritable(loaded.Context.Paths.ConfigHome); err != nil {
			cli.reportConfigRefusal("config "+action, home, err)
			return 1
		}
	}
	if request.Git && (!definition.Syncable || definition.Sensitive) {
		cli.errorf("config %s: %s cannot be saved in Git", action, request.Name)
		return 2
	}
	if action == "set" || action == "unset" {
		if err := configScalarAuthoringRefusal(loaded, definition, request); err != nil {
			cli.reportConfigRefusal("config "+action, home, err)
			return 2
		}
		return cli.runPreparedConfigMutation(ctx, loaded, append([]string{action}, arguments...), request.AssumeYes, func(prepared *preparedCommand) error {
			return prepared.prepareConfigScalar(ctx, action, arguments, true)
		})
	}

	if definition.Kind != config.SettingFile {
		cli.errorf(
			"config %s: %s is a scalar setting; use config set",
			action, request.Name,
		)
		return 2
	}
	target, err := cli.settingsService().FilePath(loaded, request)
	if err != nil {
		cli.errorf("config %s: %v", action, err)
		return 2
	}
	snapshot, err := settings.ReadTarget(target)
	if err != nil {
		cli.errorf("config %s: %v", action, err)
		return 1
	}
	var content []byte
	if action == "import" {
		source := request.InputPath
		if !filepath.IsAbs(source) {
			source = filepath.Join(cli.options.WorkingDir, source)
		}
		content, err = settings.ReadInput(source)
	} else {
		draft := snapshot.Content
		if request.Git {
			draft, err = settings.ReadInput(loaded.Environment[request.Name])
			if err != nil {
				cli.errorf("config edit: %v", err)
				return 1
			}
		}
		content, err = cli.editConfigAuthoringFile(ctx, draft)
	}
	if err != nil {
		cli.errorf("config %s: %v", action, err)
		return 1
	}
	if err := config.ValidateNonSecretContent(request.Name, string(content)); err != nil {
		cli.errorf("config %s: %v", action, err)
		return 1
	}
	if request.Git {
		return cli.runConfigGitAuthoring(ctx, loaded, []settings.Request{request}, content)
	}
	return cli.runPreparedConfigMutation(ctx, loaded, append([]string{action}, arguments...), request.AssumeYes, func(prepared *preparedCommand) error {
		return prepared.attachConfigFileDraft(request, target, snapshot, content)
	})
}

func sameConfigAuthoringSnapshot(left, right config.PersistentFileSnapshot) bool {
	return left.Exists == right.Exists && bytes.Equal(left.Content, right.Content)
}

// configScalarAuthoringRefusal reports every independent refusal of one typed
// scalar write before planning.
func configScalarAuthoringRefusal(loaded config.Loaded, definition config.SettingDefinition, request settings.Request) error {
	syntax, writable := configScalarSyntaxRefusal(loaded.Catalog, definition, request)
	refusals := []error{syntax}
	if writable {
		if request.Action == "set" && request.Name == "CODING_TOOL_INTEGRATIONS" {
			refusals = append(refusals, loaded.Catalog.CheckSelectableIntegrations(strings.Fields(request.Value)))
		}
		refusals = append(refusals, configScalarStateRefusals(loaded, request)...)
	}
	return domain.CollectRefusals(refusals...)
}

// configScalarSyntaxRefusal checks one value on its own. A setting that
// cannot be written this way is not writable, so state checks do not apply.
func configScalarSyntaxRefusal(catalog config.Catalog, definition config.SettingDefinition, request settings.Request) (error, bool) {
	if request.Git && (!definition.Syncable || definition.Sensitive) {
		return configPublicRefusal(request.Name + " cannot be saved in Git"), false
	}
	if definition.Kind != config.SettingScalar {
		return configPublicRefusal(request.Name + " is a file setting; use config import or config edit"), false
	}
	if request.Action == "set" {
		return catalog.ValidateSetting(request.Scope, request.Name, request.Value, request.Git), true
	}
	return nil, true
}

// configScalarStateRefusals checks one value against the configuration state
// it must be consistent with: the current state for a single write, or the
// combined target state for a batch.
func configScalarStateRefusals(state config.Loaded, request settings.Request) []error {
	var refusals []error
	if request.Action == "set" && request.Name == "CODING_TOOL_INTEGRATIONS" {
		requested := strings.Fields(request.Value)
		if _, err := state.Catalog.ResolveIntegrationSelection(state.Environment, requested); err != nil {
			refusals = append(refusals, err)
		}
		refusals = append(refusals, configScalarIntegrationRoleRefusal(state, request))
	}
	if request.Scope == config.ScopeYard && request.Name == "YARD_TEMPLATE" {
		refusals = append(refusals, config.ValidateYardTemplateIntegrations(state, request.Value))
	}
	return refusals
}

func configScalarIntegrationRoleRefusal(state config.Loaded, request settings.Request) error {
	if request.Scope == config.ScopeYard && !state.Integrations.AllowsCodingTools && strings.TrimSpace(request.Value) != "" {
		return domain.NewConfigRefusal(domain.ConfigRoleForbidsCodingTools)
	}
	return nil
}

// Git assignments are also checked against their combined resolver state.
func (cli *CLI) configGitScalarsRefusal(loaded config.Loaded, requests []settings.Request) error {
	var refusals []error
	seen := make(map[string]string, len(requests))
	for _, request := range requests {
		definition, err := configAuthoringDefinition(loaded.Catalog, request.Action, request.Scope, request.Name, false)
		if err != nil {
			refusals = append(refusals, configNamedRefusal{request.Name, err})
			continue
		}
		if prior, ok := seen[definition.Name]; ok {
			refusals = append(refusals, configPublicRefusal(prior+" and "+request.Name+" assign the same setting"))
		}
		seen[definition.Name] = request.Name
		syntax, writable := configScalarSyntaxRefusal(loaded.Catalog, definition, request)
		refusals = append(refusals, syntax)
		if writable && definition.Name == "CODING_TOOL_INTEGRATIONS" {
			refusals = append(refusals, loaded.Catalog.CheckSelectableIntegrations(strings.Fields(request.Value)))
		}
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		return configUsage(err)
	}
	target, err := cli.configGitScalarsTarget(loaded, requests)
	if err != nil {
		return fmt.Errorf("combined configuration: %w", err)
	}
	for _, request := range requests {
		refusals = append(refusals, configScalarStateRefusals(target, request)...)
	}
	return domain.CollectRefusals(refusals...)
}

// configGitScalarsTarget loads the selected yard with the assignments applied
// to the Git settings cache of their scope, keeping every other layer.
func (cli *CLI) configGitScalarsTarget(loaded config.Loaded, requests []settings.Request) (config.Loaded, error) {
	paths := loaded.Context.Paths
	yard := loaded.Context.YardName
	if yard == "" {
		yard = "default"
	}
	root := filepath.Join(paths.ConfigHome, filepath.FromSlash(config.GitSettingsRelativePath))
	path := filepath.Join(root, "config.env")
	switch requests[0].Scope {
	case config.ScopeShared:
		path = filepath.Join(root, "overrides", "shared", "config.env")
	case config.ScopeYard:
		path = filepath.Join(root, "yards", yard, "config.env")
	}
	content, err := settings.ReadInput(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return config.Loaded{}, err
	}
	content, err = cli.catalog.EditPersistentAssignmentsContent(path, content, settings.Assignments(requests))
	if err != nil {
		return config.Loaded{}, err
	}
	draft, err := os.CreateTemp("/tmp", "subyard-config-draft-*") //nolint:forbidigo // scratch draft, never published
	if err != nil {
		return config.Loaded{}, err
	}
	defer os.Remove(draft.Name())
	err = draft.Chmod(0o600)
	if err == nil {
		_, err = draft.Write(content)
	}
	if closeErr := draft.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return config.Loaded{}, err
	}
	environment := maps.Clone(cli.baseEnv)
	environment["SUBYARD_CONFIG_HOME"] = paths.ConfigHome
	environment["SUBYARD_CONFIG_DIR"] = paths.ConfigDir
	environment["SUBYARD_HOME"] = paths.DataHome
	delete(environment, "SUBYARD_YARD")
	return config.Load(config.LoadOptions{Resources: cli.operationResourceRegistry, RepositoryRoot: cli.options.RepositoryRoot,
		OperatorHome: paths.OperatorHome, YardName: yard, Environment: environment, FileOverrides: map[string]string{path: draft.Name()}})
}

func parseConfigAuthoringRequest(
	action string,
	arguments []string,
	assumeYes bool,
) (settings.Request, error) {
	requests, err := parseConfigAuthoringRequests(action, arguments, assumeYes)
	if err != nil {
		return settings.Request{}, err
	}
	if len(requests) != 1 {
		return settings.Request{}, errors.New("expects one setting")
	}
	return requests[0], nil
}

// parseConfigAuthoringRequests accepts one setting, or several SETTING VALUE
// pairs for config set in the same scope and storage layer.
func parseConfigAuthoringRequests(
	action string,
	arguments []string,
	assumeYes bool,
) ([]settings.Request, error) {
	request := settings.Request{Action: action, AssumeYes: assumeYes}
	var positional []string
	for index := 0; index < len(arguments); index++ {
		switch arguments[index] {
		case "--scope":
			if index+1 >= len(arguments) {
				return nil, configPublicRefusal("--scope needs a value")
			}
			index++
			if request.Scope != "" {
				return nil, configPublicRefusal("--scope may be specified only once")
			}
			request.Scope = config.SettingScope(arguments[index])
		case "--local", "--git":
			if request.Storage != "" {
				return nil, configPublicRefusal("choose --local or --git only once")
			}
			request.Storage = arguments[index]
			request.Git = request.Storage == "--git"
		case "--pull":
			request.Pull = true
		case "-y", "--yes":
			request.AssumeYes = true
		default:
			positional = append(positional, arguments[index])
		}
	}
	switch request.Scope {
	case config.ScopeShared, config.ScopeHost, config.ScopeYard:
	case "":
		return nil, configPublicRefusal(
			"--scope shared, --scope host or --scope yard is required",
		)
	default:
		return nil, configPublicRefusal("unsupported scope; use shared, host or yard")
	}
	if request.Pull && (!request.Git || action != "set" && action != "unset") {
		return nil, configPublicRefusal("--pull needs config set or config unset with --git")
	}
	if action == "set" {
		if len(positional) == 0 || len(positional)%2 != 0 {
			return nil, configPublicRefusal("expects SETTING VALUE pairs")
		}
		requests := make([]settings.Request, 0, len(positional)/2)
		for index := 0; index < len(positional); index += 2 {
			pair := request
			pair.Name, pair.Value = positional[index], positional[index+1]
			requests = append(requests, pair)
		}
		return requests, nil
	}
	expected := 1
	if action == "import" {
		expected = 2
	}
	if len(positional) != expected {
		return nil, configPublicRefusal(fmt.Sprintf("expects %d positional argument(s)", expected))
	}
	request.Name = positional[0]
	if action == "import" {
		request.InputPath = positional[1]
	}
	return []settings.Request{request}, nil
}

// configBatchSet is a config set of several local assignments, which loads
// the selected yard despite an interrupted transaction so it can report the
// storage refusal alongside its assignment refusals.
func configBatchSet(arguments []string) bool {
	verbs := grammar.ConfigVerbs(arguments)
	if len(verbs) == 0 || verbs[0] != "set" {
		return false
	}
	requests, err := parseConfigAuthoringRequests("set", verbs[1:], false)
	return err == nil && len(requests) > 1 && !requests[0].Git
}

// A failed selected-yard load still permits checking arguments and inspecting
// other yards affected by a shared or host edit. Argument refusals are returned
// separately from configuration refusals so each keeps its own diagnostic.
func (cli *CLI) collectConfigAuthoringRefusals(home, yard string, arguments []string, loadErr error) (string, error, error) {
	args := grammar.ConfigVerbs(arguments)
	if len(args) == 0 || !slices.Contains([]string{"set", "unset", "import", "edit"}, args[0]) {
		return "", nil, loadErr
	}
	action := args[0]
	requests, err := parseConfigAuthoringRequests(action, args[1:], false)
	if err != nil {
		return action, err, loadErr
	}
	var argumentErrs []error
	if action == "set" || action == "unset" {
		_, argumentErrs = checkLocalBatchAssignments(cli.catalog, requests)
	} else if _, err := configAuthoringDefinition(cli.catalog, action, requests[0].Scope, requests[0].Name, true); err != nil {
		argumentErrs = append(argumentErrs, err)
	}
	argumentErr := domain.CollectRefusals(argumentErrs...)
	if requests[0].Scope == config.ScopeYard || home == "" || !domain.SafeName(yard) {
		return action, argumentErr, loadErr
	}
	names, err := config.LocalBatchYardNames(home)
	refusals := []error{loadErr, err}
	for _, name := range names {
		if name == yard {
			continue
		}
		if _, err := cli.resolveContextWithYardSettings(name, ""); err != nil {
			refusals = append(refusals, fmt.Errorf("yard %s: %w", name, err))
		}
	}
	return action, argumentErr, domain.CollectRefusals(refusals...)
}

func configScalarAuthoringPath(
	loaded config.Loaded,
	scope config.SettingScope,
) (string, error) {
	switch scope {
	case config.ScopeShared:
		return filepath.Join(
			loaded.Context.Paths.ConfigHome, "overrides", "shared", "config.env",
		), nil
	case config.ScopeHost:
		return filepath.Join(loaded.Context.Paths.ConfigHome, "config.env"), nil
	case config.ScopeYard:
		return config.LocalYardSettingsFile(filepath.Join(loaded.Context.Paths.ConfigHome, "yards"), firstNonempty(loaded.Context.YardName, "default"))
	default:
		return "", errors.New("unsupported persistent scope")
	}
}

func (cli *CLI) planConfigAction(
	ctx context.Context,
	loaded config.Loaded,
	action string,
	assumeYes bool,
	unchanged bool,
	consequence string,
) bool {
	orchestrator := cli.operationOrchestrator(cli.operationID(), loaded, nil, nil)
	_, err := orchestrator.PlanAction(
		ctx, loaded.Context, "config "+action, domain.RemoteOnOwner,
		domain.ActionID("config."+action), domain.ActionDelta{
			Changed: !unchanged, Consequences: []string{consequence},
		}, assumeYes,
	)
	if err != nil {
		if errors.Is(err, application.ErrDeclined) {
			cli.errorf("config %s: operation declined", action)
		} else {
			cli.errorf("config %s: %v", action, err)
		}
		return false
	}
	return true
}

func (cli *CLI) editConfigAuthoringFile(
	ctx context.Context,
	content []byte,
) ([]byte, error) {
	editor := cli.env["VISUAL"]
	if editor == "" {
		editor = cli.env["EDITOR"]
	}
	if editor == "" {
		return nil, errors.New("VISUAL or EDITOR must name an editor executable")
	}
	if strings.ContainsAny(editor, " \t\r\n\x00") {
		return nil, errors.New(
			"VISUAL or EDITOR must be one executable path without arguments",
		)
	}
	directory, err := os.MkdirTemp("", ".subyard-config-edit-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(directory)
	if err := os.Chmod(directory, 0o700); err != nil {
		return nil, err
	}
	draft := filepath.Join(directory, "setting")
	if err := os.WriteFile(draft, content, 0o600); err != nil { //nolint:forbidigo // editor draft in a private scratch directory
		return nil, err
	}
	command := exec.CommandContext(ctx, editor, draft)
	command.Env = environmentList(cli.env, nil)
	command.Stdin = cli.options.Stdin
	command.Stdout = cli.options.Stdout
	command.Stderr = cli.options.Stderr
	if err := command.Run(); err != nil {
		return nil, fmt.Errorf("editor failed: %w", err)
	}
	return settings.ReadInput(draft)
}

func readConfigPersistentSnapshot(root, path string) (config.PersistentFileSnapshot, error) {
	snapshot, err := config.ReadPersistentFileSnapshot(root, path)
	if errors.Is(err, os.ErrNotExist) {
		return config.PersistentFileSnapshot{}, nil
	}
	return snapshot, err
}

// configNamedRefusal labels a setting-name refusal with the requested name when
// it has the shape of a setting name; it is an argument, never a value.
type configNamedRefusal struct {
	name  string
	cause error
}

func (err configNamedRefusal) Error() string { return err.name + ": " + err.cause.Error() }
func (err configNamedRefusal) Unwrap() error { return err.cause }

// PublicConfigLabel names the requested setting only when it has the shape of a
// setting name; config.Diagnose renders the cause and its next steps beneath it.
func (err configNamedRefusal) PublicConfigLabel() string {
	if _, ok := domain.ConfigSettingName(err.name); ok {
		return err.name
	}
	return ""
}
