package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/application/teardown"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/uninstall"
)

// teardown removes yards with this invocation's ports.
func (cli *CLI) teardown() *teardown.Service {
	incusPort, _ := cli.statusPorts()
	return &teardown.Service{
		Catalog: cli.catalog, RepositoryRoot: cli.options.RepositoryRoot, DispatcherPath: cli.options.DispatcherPath,
		Program: cli.options.Program, Environment: cli.env,
		Incus: incusPort, Grants: cli.sshAgentGrants, Network: cli.networkService,
		CommandContext: structuredCommandContext, AdapterContext: structuredAdapterContext,
		Peers: cli.powerYardContexts, Load: cli.loadInventoryLoaded,
		CheckTarget: func(ctx context.Context, loaded config.Loaded, collisions bool) error {
			owners, ownershipErr := cli.observeNativeOwner(ctx, loaded)
			var collisionErr error
			if collisions {
				collisionErr = cli.checkNativeTargets(loaded, false, owners)
			}
			return domain.CollectRefusals(collisionErr, ownershipErr)
		},
		InstalledOwner: cli.physicalOwner,
		CredentialsInitialized: func(loaded config.Loaded) (bool, error) {
			credentials, err := cli.credentialRuntime(loaded)
			return err == nil && credentials.Initialized(), err
		},
		ObserveProducers: cli.options.ObserveCoreProducers, Provenance: cli.native().TeardownProvenance(), LookPath: exec.LookPath,
		NativeAdapters: cli.options.AdapterRunner == nil,
		PrepareSudo: func(ctx context.Context, diagnostics io.Writer) error {
			return cli.prepareSudoPrivileges(ctx, diagnostics, cli.effectiveUID(), "teardown")
		},
		SudoPreauthorized: cli.sudoPreauthorized, ApplyEgress: cli.applyEgressAsRoot, Diagnostics: writeAdapterDiagnostics,
		RetirePending: cli.retireTornDownActivationPending,
		Recovery:      cli.fullTeardownRecovery, OwnerLock: cli.ownerMutationLock,
		Retained: func(directory string) *teardown.Service {
			retained := cli.child(childRetainedRuntime)
			retained.options.RepositoryRoot = filepath.Join(directory, "runtime")
			retained.options.DispatcherPath = filepath.Join(retained.options.RepositoryRoot, "bin", "yard-engine")
			retained.fullTeardownRecovery = directory
			return retained.teardown()
		},
		Runner: func(operationID string, admitted config.Loaded) ports.AdapterRunner {
			definition, _ := cli.manifest.Lookup("teardown")
			return cli.operationOrchestrator(operationID, admitted, nil, &definition).Runner
		},
		RetireYardState: func(ctx context.Context, dataHome string) (func(io.Writer), error) {
			return cli.readiness().Retire(ctx, dataHome)
		},
	}
}

func prepareTeardownExecution(arguments []string) (*teardown.Execution, error) {
	execution := &teardown.Execution{RevokeAgent: true}
	for _, argument := range arguments {
		switch argument {
		case "-y", "--yes":
			execution.AssumeYes = true
		case "--keep-data":
			execution.KeepData = true
		case "--reset-config":
			execution.ResetConfig = true
		case "--full":
			execution.Full = true
		case "-h", "--help":
			return nil, errors.New("help is not an executable teardown operation")
		default:
			return nil, fmt.Errorf("unknown teardown argument %q", argument)
		}
	}
	if execution.KeepData && execution.ResetConfig {
		return nil, errors.New("--reset-config cannot be combined with --keep-data")
	}
	if execution.Full && execution.KeepData {
		return nil, errors.New("--full cannot be combined with --keep-data")
	}
	return execution, nil
}

// Scope selection is a conversation before assessment, never deletion consent.
// Read one byte at a time so a buffered reader cannot consume the later answer.
func (cli *CLI) chooseTeardownScope(yard domain.Context, arguments []string) ([]string, error) {
	execution, err := prepareTeardownExecution(arguments)
	if err != nil {
		return nil, err
	}
	if execution.Full && yard.AccessKind != domain.AccessLocal {
		return nil, errors.New("--full must run locally on the owner host; run yard teardown --full there")
	}
	if execution.Full || cli.env["ASSUME_YES"] == "1" || cli.promptInputTerminal == nil || !cli.promptInputTerminal() {
		return arguments, nil
	}
	for _, argument := range arguments {
		if argument == "--yes" || argument == "-y" {
			return arguments, nil
		}
	}
	owner := "this local owner host"
	if yard.AccessKind != domain.AccessLocal {
		owner = yard.OwnerEndpoint
	}
	fmt.Fprintf(cli.options.Stdout, "Teardown scope for yard %s on %s:\n  1. Only this yard (default)\n  2. Fully remove Subyard and all local yards on the owner host\nSelect [1/2], or q to cancel: ", yard.YardName, owner)
	for {
		var answer strings.Builder
		one := []byte{0}
		for {
			n, readErr := cli.options.Stdin.Read(one)
			if n != 0 {
				if one[0] == '\n' {
					break
				}
				if answer.Len() >= 32 {
					return nil, errors.New("teardown scope answer is too long")
				}
				answer.WriteByte(one[0])
			}
			if readErr != nil {
				return nil, fmt.Errorf("%w: teardown scope input ended", domain.ErrOperationDeclined)
			}
		}
		switch strings.TrimSpace(strings.ToLower(answer.String())) {
		case "", "1":
			return arguments, nil
		case "2":
			selected := append(append([]string{}, arguments...), "--full")
			if _, err := prepareTeardownExecution(selected); err != nil {
				return nil, err
			}
			if yard.AccessKind != domain.AccessLocal {
				return nil, errors.New("full removal must run locally on the owner host")
			}
			return selected, nil
		case "q", "quit", "cancel":
			return nil, domain.ErrOperationDeclined
		default:
			fmt.Fprint(cli.options.Stdout, "Select 1, 2, or q: ")
		}
	}
}

func (prepared *preparedCommand) bindFullInstallation() error {
	if prepared.CLI.fullTeardownRecovery == "" {
		actualRuntime := uninstall.RuntimeRootOf(prepared.CLI.options.RepositoryRoot, "")
		if actualRuntime != "" {
			self, readErr := uninstall.ReadInstallationFile(filepath.Join(actualRuntime, uninstall.ManifestName), "", uint32(os.Getuid()))
			if readErr == nil {
				for name, value := range map[string]string{"SUBYARD_HOME": self.DataHome, "SUBYARD_CONFIG_HOME": self.ConfigHome} {
					if explicit := prepared.CLI.baseEnv[name]; explicit != "" && explicit != value {
						return config.OwnerMetadataError(filepath.Join(actualRuntime, uninstall.ManifestName), "full uninstall installation "+name, "selects another installation; run full removal from its own launcher", name+": stored="+config.QuoteMetadataPath(value)+", current="+config.QuoteMetadataPath(explicit), nil)
					}
					prepared.CLI.env[name] = value
				}
				prepared.CLI.env["YARD_RUNTIME_ROOT"] = self.RuntimeRoot
				loaded, loadErr := prepared.CLI.loadContext(prepared.Loaded.Context.YardName)
				if loadErr != nil {
					return loadErr
				}
				prepared.Loaded = loaded
			} else if !uninstall.InstallationAbsent(readErr) {
				return readErr
			}
		}
	}
	return nil
}

// Each entry point decides what to do when there is no saved plan to resume.
func (cli *CLI) runFullTeardownRecovery(ctx context.Context, args []string) (code int, noStore bool) {
	assumeYes := false
	if len(args) == 2 && args[1] == "--yes" {
		assumeYes = true
		args = args[:1]
	}
	if len(args) != 1 {
		cli.errorf("usage: yard _uninstall-resume /exact/recovery/directory")
		return 2, false
	}
	store := uninstall.RecoveryStore{Directory: args[0], UID: uint32(os.Getuid())}
	saved, err := store.ReadForResume(ctx)
	if errors.Is(err, uninstall.ErrNoRecoveryStore) {
		return 0, true
	}
	if err != nil {
		var cleanupErr uninstall.EmptyRecoveryCleanupError
		if errors.As(err, &cleanupErr) {
			cli.errorf("could not remove empty full uninstall recovery directory %s: %v. Retry the same command.", store.Directory, cleanupErr)
			return 1, false
		}
		var legacy uninstall.LegacyRecoverySchemaError
		if errors.As(err, &legacy) {
			cli.errorf("%v", err)
			return 1, false
		}
		cli.errorf("full uninstall recovery at %s: %v; retain this protected store and restore its ORIGINAL approved inventory before continuing", store.Directory, err)
		return 1, false
	}
	cli.fullTeardownRecovery = store.Directory
	loaded := config.Loaded{Catalog: cli.catalog, Environment: map[string]string{}, Context: domain.Context{AccessKind: domain.AccessLocal, YardName: "default", Paths: domain.RuntimePaths{DataHome: saved.Installation.DataHome, ConfigHome: saved.Installation.ConfigHome, RepositoryRoot: cli.options.RepositoryRoot, ConfigDir: filepath.Join(cli.options.RepositoryRoot, "config"), OperatorHome: cli.env["HOME"]}}}
	if len(saved.Yards) > 0 {
		loaded.Context = saved.Yards[0].Context
		loaded.Environment = saved.Yards[0].Environment
	}
	cli.setNoAudit()
	definition, _ := cli.manifest.Lookup("teardown")
	prepared, err := cli.prepareCommand(ctx, prepareCommandRequest{Definition: definition, Loaded: loaded, Arguments: []string{"--full"}})
	if err != nil {
		return cli.reportPreparationError(definition, err), false
	}
	defer prepared.Close()
	return cli.runPreparedCommand(ctx, prepared, assumeYes), false
}

// A removed yard has no runtime left to wait for its init.
func (cli *CLI) retireTornDownActivationPending(loaded config.Loaded) error {
	if loaded.Context.AccessKind != domain.AccessLocal {
		return nil
	}
	if err := removeYardActivationPendingRecords(loaded.Context.Paths.ConfigHome, loaded.Context.YardName, cli.yardScopedRuntimeIDs()); err != nil {
		return fmt.Errorf("retire pending activation records of the removed yard: %w", err)
	}
	return nil
}
