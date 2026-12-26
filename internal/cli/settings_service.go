package cli

import (
	"context"
	"io"

	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/ports"
)

// settingsService changes the configuration with the current call state of this
// invocation: its streams, environment and shared SSH connection.
func (cli *CLI) settingsService() *settings.Service {
	return &settings.Service{Catalog: cli.catalog, Environment: cli.baseEnv, GitEnvironment: cli.env,
		Program: cli.options.Program, RepositoryRoot: cli.options.RepositoryRoot, WorkingDirectory: cli.options.WorkingDir,
		Clock: cli.options.Clock, Stdout: cli.options.Stdout,
		Native:     cli.native().Settings(),
		Connection: func() ports.GitConnection { return cli.configGitSSH }, Share: cli.shareConfigGitSSH,
		Load: cli.loadInventoryLoaded, LoadTarget: cli.loadConfigTarget, LoadAddresses: cli.loadNativeTargetContext,
		Guests: cli.statusPorts, Resources: cli.resourceService,
		NoteUninitialized: cli.noteYardUninitialized, Installed: cli.installedReleaseTarget,
		PendingInit: pendingInitSettings, PendingEffective: cli.pendingEffectiveSettings,
		Finding:     cli.configFinding,
		WithOutput:  func(output io.Writer) *settings.Service { return cli.withOutput(output).settingsService() },
		CheckNative: cli.checkNativeTargets, Hold: lockIntegrationYard, Applier: cli.configApplier, VerifyApply: cli.verifyConfigApply,
		AdmitRefresh: cli.configConsumerAdmission, ReceivedSteps: cli.configReceivedSteps,
		ResourceRegistry: cli.operationResourceRegistry, InstalledRelease: cli.installedReleaseHome,
		Platform: cli.settingsPlatform, PublishIdentity: cli.publishAppliedIdentityHint}
}

// loadConfigTarget loads one yard of a target list: a release activation and a
// prospective change read the desired files, everything else the installed ones.
func (cli *CLI) loadConfigTarget(ctx context.Context, yard string, loaded config.Loaded) (config.Loaded, error) {
	if cli.activation != nil || loaded.ProspectiveFiles != nil {
		return cli.resolveReleaseTransitionContext(ctx, yard, loaded.Context.Paths.ConfigHome, loaded.ProspectiveFiles)
	}
	return cli.loadInventoryLoaded(yard, loaded)
}

func (cli *CLI) configFinding(cause error, yard, phase, command, action, configHome string) error {
	return materializedConfigActivationError{cause, yard, phase, command, action, configHome}
}

// shareConfigGitSSH starts the command-scoped SSH sharing for the effective
// remotes. It returns an idempotent release that closes it.
func (cli *CLI) shareConfigGitSSH(ctx context.Context, directory string, remotes []ports.GitRemote) func() {
	if cli.configGitSSH != nil {
		return func() {}
	}
	connection := cli.native().Settings().Git.Share(ctx, directory, cli.env, cli.options.Stderr, remotes)
	if connection == nil {
		return func() {}
	}
	cli.configGitSSH = connection
	return func() {
		if cli.configGitSSH == connection {
			cli.configGitSSH = nil
		}
		connection.Close()
	}
}

// withOutput is this invocation with its results written to output.
func (cli *CLI) withOutput(output io.Writer) *CLI {
	copyCLI := cli.child(childOutput)
	copyCLI.options.Stdout, copyCLI.options.Stderr = output, output
	return copyCLI
}

// configApplier writes the configuration files of one yard. An in-process apply
// uses the migration child's ownership semantics under the barrier this command
// holds: one admission per operator command. Every other apply runs the
// ordinary child, admitted on its own.
func (cli *CLI) configApplier(inProcess bool, output io.Writer) ports.ConfigApplier {
	switch {
	case cli.options.Config != nil:
		return cli.options.Config
	case inProcess:
		return releaseTransitionConfigApplier{cli: cli.withOutput(output)}
	}
	return dispatcherConfigApplier{path: cli.options.DispatcherPath, environment: cli.baseEnv, stdout: output, stderr: output}
}

func (cli *CLI) verifyConfigApply(ctx context.Context, targets []settings.Target, expected map[string]string, output io.Writer) error {
	_, err := cli.withOutput(output).configStatus(ctx, targets, true, expected)
	return err
}

// configConsumerAdmission decides how a sync refreshes its consumer yards after
// it published; a release transition child is admitted by its parent.
func (cli *CLI) configConsumerAdmission(ctx context.Context, yard string, names []string) (inProcess bool, finish func() error, err error) {
	if cli.releaseTransitionChild {
		return false, func() error { return nil }, nil
	}
	return cli.consumerRefreshAdmission(ctx, yard, names)
}

func (cli *CLI) settingsPlatform(loaded config.Loaded) ports.InitPlatform {
	return cli.initPlatform(loaded, nil)
}

// installedReleaseHome is the configuration root of the installed release, if
// this host has one.
func (cli *CLI) installedReleaseHome() (string, bool, error) {
	options, available, err := cli.mutationGateReleaseOptions()
	return options.ConfigHome, available, err
}
