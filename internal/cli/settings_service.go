package cli

import (
	"context"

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
		Finding: cli.configFinding}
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
