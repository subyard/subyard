package cli

import (
	"context"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/application/yards"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/credentialruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
)

type credentialAdapter struct{ prepared credentialruntime.Prepared }

func (adapter credentialAdapter) Run(
	ctx context.Context,
	request domain.AdapterRequest,
	_ io.Reader,
) (domain.AdapterResult, string, error) {
	if request.Adapter != "credential" || request.Action != "execute" {
		return domain.AdapterResult{}, "", errors.New("unsupported credential adapter request")
	}
	if err := adapter.prepared.Execute(ctx); err != nil {
		return domain.AdapterResult{}, "", err
	}
	return domain.AdapterResult{
		Schema: domain.AdapterProtocolSchema, OperationID: request.OperationID, Status: "ok",
	}, "", nil
}

func (cli *CLI) credentialRuntime(loaded config.Loaded) (*credentialruntime.Runtime, error) {
	return cli.credentialRuntimeWithStreams(
		loaded, cli.options.Stdin, cli.options.Stdout, cli.options.Stderr,
	)
}

func credentialKeysRoot(loaded config.Loaded) string {
	if root := loaded.Environment["SUBYARD_KEYS_ROOT"]; root != "" {
		return root
	}
	return filepath.Join(loaded.Context.Paths.ConfigHome, "keys")
}

func (cli *CLI) credentialRuntimeWithStreams(
	loaded config.Loaded,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
) (*credentialruntime.Runtime, error) {
	yardID, _ := yards.KeysID(loaded.Context)
	return credentialruntime.New(credentialruntime.Config{
		RepositoryRoot:    cli.options.RepositoryRoot,
		Root:              credentialKeysRoot(loaded),
		ConsumerRoot:      credentialConsumerRoot(loaded),
		ToolsDirectory:    loaded.Environment["SUBYARD_KEYS_TOOLS_DIR"],
		HostBase:          loaded.Context.Paths.HostBase,
		Context:           loaded.Context.YardName,
		Program:           cli.options.Program,
		ContextID:         yardID,
		Dispatcher:        cli.options.DispatcherPath,
		Environment:       environmentList(cli.env, loaded.Environment),
		TargetEnvironment: environmentList(cli.baseEnv, nil),
		Stdin:             stdin,
		Stdout:            stdout,
		Stderr:            stderr,
		SharesConsumerRoot: func(yard string) (bool, error) {
			return cli.sharesConsumerRoot(yard, loaded)
		},
		Resolve: func(_ context.Context, name string) (credentialruntime.Target, error) {
			return cli.credentialYard(name, loaded)
		},
		ResolveTrust: func(ctx context.Context, name string) (credentialruntime.Target, error) {
			return cli.credentialTrustTarget(ctx, name, loaded)
		},
		PinnedSSH: func(ctx context.Context, destination string) ([]string, func(), error) {
			return cli.hosts().CredentialSSH(ctx, loaded, destination)
		},
	})
}

func credentialConsumerRoot(loaded config.Loaded) string {
	if root := loaded.Environment["SUBYARD_KEYS_CONSUMER_ROOT"]; root != "" {
		return root
	}
	return filepath.Join(loaded.Context.Paths.ConfigHome, "generated")
}

// sharesConsumerRoot reports whether a local yard with this name or stable ID
// has the consumer root of loaded. A yard whose ID or settings cannot be read
// may be the one, unless another yard is.
func (cli *CLI) sharesConsumerRoot(yard string, loaded config.Loaded) (bool, error) {
	root, _ := os.Stat(credentialConsumerRoot(loaded)) // it exists: a file in it is in question
	names, unknown := config.YardNames(loaded.Context.Paths.ConfigHome)
	for _, name := range names {
		id, err := config.ReadYardID(loaded.Context.Paths.ConfigHome, name)
		if name == yard || err == nil && id == yard {
			var other config.Loaded
			other, err = cli.loadInventoryLoaded(name, loaded)
			otherRoot, _ := os.Stat(credentialConsumerRoot(other))
			if err == nil && other.Context.AccessKind == domain.AccessLocal && os.SameFile(root, otherRoot) {
				return true, nil
			}
		}
		if err != nil {
			unknown = errors.Join(unknown, fmt.Errorf("yard %s: %w", name, err))
		}
	}
	return false, unknown
}

func (cli *CLI) printSummaryCredentialRotationHint(ctx context.Context, loaded config.Loaded) {
	// Inventory reporting owns registration errors. Usable names can still be checked.
	names, _ := config.YardNames(loaded.Context.Paths.ConfigHome)
	var seenRoots []os.FileInfo
	seenUnreadablePaths := make(map[string]struct{})
	for _, name := range names {
		local, err := cli.loadInventoryLoaded(name, loaded)
		if err != nil || local.Context.AccessKind != domain.AccessLocal {
			continue
		}
		root := credentialKeysRoot(local)
		info, err := os.Stat(root)
		if err != nil {
			path := filepath.Clean(root)
			if _, seen := seenUnreadablePaths[path]; seen {
				continue
			}
			seenUnreadablePaths[path] = struct{}{}
		} else {
			if slices.ContainsFunc(seenRoots, func(seen os.FileInfo) bool { return os.SameFile(seen, info) }) {
				continue
			}
			seenRoots = append(seenRoots, info)
		}
		cli.printCredentialRotationHint(ctx, local, "")
	}
}

func (cli *CLI) printCredentialRotationHint(ctx context.Context, loaded config.Loaded, indent string) {
	runtime, err := cli.credentialRuntimeWithStreams(loaded, nil, io.Discard, io.Discard)
	var hint string
	if err == nil {
		bounded, cancel := context.WithTimeout(ctx, profile.ReadinessTimeout)
		defer cancel()
		hint, err = runtime.PQRotationHint(bounded)
	}
	if err != nil {
		command := credentialruntime.YardCommand(cli.options.Program, loaded.Context.YardName)
		hint = fmt.Sprintf("keys     post-quantum rotation readiness unknown (run: %s keys status)", command)
	}
	if hint != "" {
		fmt.Fprintln(cli.options.Stdout, indent+hint)
	}
}

func publicKeysCommandName(arguments []string) string {
	name := "keys"
	for _, argument := range arguments {
		if argument == "-y" || argument == "--yes" {
			continue
		}
		if !strings.HasPrefix(argument, "-") {
			return name + " " + argument
		}
		break
	}
	return name
}

func keysQuery(arguments []string) bool {
	return credentialruntime.PublicQuery(arguments)
}

func keysProtected(arguments []string) bool {
	arguments = grammar.WithoutConsent(arguments)
	if len(arguments) > 0 && arguments[0] == "import" {
		return !credentialruntime.ImportPreview(arguments[1:])
	}
	return grammar.KeysProtected(arguments)
}

func keysAssumeYes(arguments []string) bool {
	for _, argument := range arguments {
		if argument == "-y" || argument == "--yes" {
			return true
		}
	}
	return false
}

func (cli *CLI) runKeys(
	ctx context.Context,
	loaded config.Loaded,
	definition command.Definition,
	arguments []string,
) int {
	if grammar.KeysExact(definition, arguments) || definition.Name == "keys" && keysProtected(arguments) {
		return cli.runPreparedKeys(ctx, loaded, definition, arguments)
	}
	runtime, err := cli.credentialRuntime(loaded)
	if err != nil {
		cli.errorf("keys: %v", err)
		return 1
	}
	prepared, err := runtime.Prepare(ctx, definition.Arg0, grammar.WithoutConsent(arguments))
	if err != nil {
		cli.errorf("keys: %v", err)
		var usage domain.UsageError
		if errors.As(err, &usage) {
			return 2
		}
		return 1
	}
	assumeYes := definition.Visibility != command.VisibilityPublic ||
		cli.env["ASSUME_YES"] == "1" || keysAssumeYes(arguments)
	name := definition.Name
	if definition.Name == "keys" {
		name = publicKeysCommandName(arguments)
	}
	orchestrator := cli.operationOrchestrator(cli.operationID(), loaded, nil, &definition)
	plan, err := orchestrator.PlanAction(
		ctx, loaded.Context, name, domain.RemotePolicy(definition.Remote), prepared.Action,
		domain.ActionDelta{Changed: prepared.Changed, Consequences: prepared.Consequences},
		assumeYes,
	)
	if err != nil {
		if errors.Is(err, application.ErrDeclined) {
			cli.errorf("operation declined")
		} else {
			cli.errorf("plan %s: %v", name, err)
		}
		return 1
	}
	orchestrator.Runner = credentialAdapter{prepared: prepared}
	result, _, err := orchestrator.RunAdapter(ctx, plan, domain.AdapterRequest{
		Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID,
		Adapter: "credential", Action: "execute",
	}, nil)
	if err != nil {
		cli.errorf("%s: %v", name, err)
		var usage domain.UsageError
		if errors.As(err, &usage) {
			return 2
		}
		return 1
	}
	if result.Status != "ok" {
		cli.errorf("%s returned %s", name, result.Status)
		return 1
	}
	return 0
}

func (cli *CLI) runRemoteKeys(ctx context.Context, loaded config.Loaded, definition command.Definition, arguments []string) int {
	if keysProtected(arguments) {
		cli.errorf("keys: protected credential input requires the owner host; run this command on the owner")
		return 1
	}
	if grammar.KeysExact(definition, arguments) {
		return cli.runPreparedKeys(ctx, loaded, definition, arguments)
	}
	return cli.forwardRemote(ctx, loaded.Context, definition.Name, arguments)
}

// credentialYard is the credential target that the yard name addresses.
func (cli *CLI) credentialYard(name string, loaded config.Loaded) (credentialruntime.Target, error) {
	if !domain.SafeName(name) {
		return credentialruntime.Target{}, fmt.Errorf("invalid credential target %q", name)
	}
	targetLoaded, err := cli.loadInventoryLoaded(name, loaded)
	if err != nil {
		return credentialruntime.Target{}, err
	}
	if targetLoaded.Context.AccessKind == domain.AccessRemote {
		return credentialruntime.Target{
			Name: name, Transport: "ssh", Destination: targetLoaded.Context.OwnerEndpoint,
			OwnerYardName: targetLoaded.Context.OwnerYardName,
		}, nil
	}
	return credentialruntime.Target{Name: name, Transport: "local"}, nil
}

// credentialTrustTarget finds what `keys trust @name` addresses: a registered
// yard keeps its route, also while the list of connected hosts is unreadable,
// and any other name must be the HostID of a connected host. A name that means
// both is refused unless both lead to the same place.
func (cli *CLI) credentialTrustTarget(ctx context.Context, name string, loaded config.Loaded) (credentialruntime.Target, error) {
	var none, yard credentialruntime.Target
	yardErr := error(config.ErrUnknownYard)
	if domain.SafeName(name) {
		if yard, yardErr = cli.credentialYard(name, loaded); yardErr != nil && !errors.Is(yardErr, config.ErrUnknownYard) {
			return none, yardErr
		}
	}
	host, connected, err := cli.hosts().RegisteredHost(loaded, name)
	switch {
	case yardErr == nil && (err != nil || !connected):
		return yard, nil
	case yardErr == nil && yard.Transport == "ssh" && yard.Destination == host.Destination:
		yard.HostID = host.HostID
		return yard, nil
	case yardErr == nil:
		return none, fmt.Errorf("%q is both a yard on this host's list and the connected host at %s; rename one of them", name, host.Destination)
	case err != nil:
		return none, err
	case !connected:
		return none, fmt.Errorf("%q is neither a yard nor a connected host; connect it with yard host add, then use the HostID from yard host list", name)
	}
	if host, err = cli.hosts().VerifyCredentialHost(ctx, loaded, name); err != nil {
		return none, err
	}
	return credentialruntime.Target{
		Name: credentialPeerName(name), Transport: "ssh", Destination: host.Destination,
		HostID: host.HostID, Fingerprint: host.Trust.Fingerprint, Pinned: true,
	}, nil
}

// credentialPeerName is the peer name of a HostID, which may hold characters
// that a peer name cannot.
func credentialPeerName(hostID string) string {
	name := strings.Map(func(char rune) rune {
		if char >= 'a' && char <= 'z' || char >= '0' && char <= '9' || char == '_' || char == '-' {
			return char
		}
		return '-'
	}, strings.ToLower(hostID))
	if name = strings.TrimLeft(name, "-_"); name == "" {
		return "host"
	}
	return name
}
