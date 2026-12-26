package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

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
			if err := cli.settingsService().GitScalarsRefusal(loaded, requests); err != nil {
				cli.reportConfigRefusal("config "+action, home, err)
				return 2
			}
		}
		return cli.runPreparedConfigMutation(ctx, loaded, append([]string{action}, arguments...), requests[0].AssumeYes, func(prepared *preparedCommand) error {
			return prepared.prepareConfigScalar(ctx, action, arguments, true)
		})
	}
	request := requests[0]
	definition, err := settings.AuthoringDefinition(loaded.Catalog, action, request.Scope, request.Name, action == "import" || action == "edit")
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
		if err := settings.ScalarRefusal(loaded, definition, request); err != nil {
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
		prepared.setGateSubject(configAuthoringSubject(loaded.Context.YardName, []settings.Request{request}))
		return prepared.attachConfigEdit(cli.settingsService().PlanDraft(loaded, request, target, snapshot, content))
	})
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
				return nil, settings.PublicRefusal("--scope needs a value")
			}
			index++
			if request.Scope != "" {
				return nil, settings.PublicRefusal("--scope may be specified only once")
			}
			request.Scope = config.SettingScope(arguments[index])
		case "--local", "--git":
			if request.Storage != "" {
				return nil, settings.PublicRefusal("choose --local or --git only once")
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
		return nil, settings.PublicRefusal(
			"--scope shared, --scope host or --scope yard is required",
		)
	default:
		return nil, settings.PublicRefusal("unsupported scope; use shared, host or yard")
	}
	if request.Pull && (!request.Git || action != "set" && action != "unset") {
		return nil, settings.PublicRefusal("--pull needs config set or config unset with --git")
	}
	if action == "set" {
		if len(positional) == 0 || len(positional)%2 != 0 {
			return nil, settings.PublicRefusal("expects SETTING VALUE pairs")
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
		return nil, settings.PublicRefusal(fmt.Sprintf("expects %d positional argument(s)", expected))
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
		_, argumentErrs = settings.CheckBatchAssignments(cli.catalog, requests)
	} else if _, err := settings.AuthoringDefinition(cli.catalog, action, requests[0].Scope, requests[0].Name, true); err != nil {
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
